package copilot

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"time"
)

const (
	geminiWindowLimit = 1 << 20
	geminiCallLimit   = 256 << 10
	geminiMaxCalls    = 1024
	geminiWindowTime  = 3 * time.Second
)

type geminiCallKey struct{ choice, call int64 }

type geminiFragment struct {
	event int
	edit  textEdit
}

type geminiStreamCall struct {
	name      string
	paths     []geminiFreePath
	args      []byte
	fragments []geminiFragment
}

type geminiStreamEvent struct {
	wire, data []byte
	edits      []textEdit
}

type geminiFreeStream struct {
	tools    geminiFreeTools
	calls    map[geminiCallKey]*geminiStreamCall
	pending  map[int64]bool
	events   []geminiStreamEvent
	size     int
	tail     []byte
	deadline time.Time
	disabled bool
}

// release 提交已完成的窗口，或逐字节释放窗口及尚未成帧的尾部并关闭适配。
func (s *geminiFreeStream) release(commit bool) []byte {
	var out []byte
	for _, event := range s.events {
		wire := event.wire
		if commit && len(event.edits) != 0 {
			data, _ := applyEdits(event.data, event.edits)
			// withData 写入一条 data 行，多行 JSON 先压成单行。
			if bytes.IndexByte(data, '\n') >= 0 {
				var compact bytes.Buffer
				if json.Compact(&compact, data) == nil {
					data = compact.Bytes()
				}
			}
			wire = withData(wire, data)
		}
		out = append(out, wire...)
	}
	s.events, s.size, s.deadline = nil, 0, time.Time{}
	if !commit {
		out = append(out, s.tail...)
		s.tail, s.calls, s.pending = nil, nil, nil
		s.disabled = true
	}
	return out
}

func geminiStreamIndex(n *jsonNode) (int64, bool) {
	if n == nil || n.kind != '0' {
		return 0, false
	}
	i, err := strconv.ParseInt(string(n.raw), 10, 64)
	return i, err == nil && i >= 0
}

func (s *geminiFreeStream) event(wire []byte) []byte {
	if s.disabled {
		return wire
	}
	if s.size+len(wire) > geminiWindowLimit || (!s.deadline.IsZero() && !time.Now().Before(s.deadline)) {
		return append(s.release(false), wire...)
	}
	data := eventData(wire)
	if bytes.Equal(bytes.TrimSpace(data), []byte("[DONE]")) {
		return append(s.release(false), wire...)
	}
	if !json.Valid(data) {
		return s.holdOrForward(wire, nil)
	}

	root := parseJSONTree(data)
	finished := make(map[int64]bool)
	choices := root.get("choices")
	if choices.isArray() {
		for _, choice := range choices.kids {
			index, ok := geminiStreamIndex(choice.get("index"))
			if !ok {
				continue
			}
			calls := choice.get("delta").get("tool_calls")
			if calls.isArray() {
				for _, call := range calls.kids {
					if !s.fragment(index, call) {
						return append(s.release(false), wire...)
					}
				}
			}
			reason := geminiString(choice.get("finish_reason"))
			if s.pending[index] {
				switch reason {
				case "length", "content_filter":
					return append(s.release(false), wire...)
				case "tool_calls", "stop":
				default:
					continue
				}
			}
			if reason != "" {
				finished[index] = true
			}
		}
	}

	out := s.holdOrForward(wire, data)
	if s.disabled || len(finished) == 0 {
		return out
	}
	for key, call := range s.calls {
		if finished[key.choice] {
			s.finishCall(call)
			delete(s.calls, key)
		}
	}
	for index := range finished {
		delete(s.pending, index)
	}
	if len(s.events) != 0 && len(s.pending) == 0 {
		return s.release(time.Now().Before(s.deadline))
	}
	return out
}

func (s *geminiFreeStream) fragment(choice int64, node *jsonNode) bool {
	index, ok := geminiStreamIndex(node.get("index"))
	if !ok {
		return true
	}
	key := geminiCallKey{choice, index}
	call := s.calls[key]
	fn := node.get("function")
	if name := geminiString(fn.get("name")); name != "" {
		paths := s.tools[name]
		if call != nil {
			// 参数开始后出现另一名称，无法可靠归属已缓存的片段。
			if call.name != name && len(call.fragments) != 0 {
				return false
			}
			delete(s.calls, key)
		}
		if len(paths) != 0 {
			if call == nil || call.name != name {
				if len(s.calls) >= geminiMaxCalls {
					return false
				}
				call = &geminiStreamCall{name: name, paths: paths}
			}
			s.calls[key] = call
		} else {
			call = nil
		}
	}
	if call == nil {
		return true
	}
	args := fn.get("arguments")
	if args == nil {
		return true
	}
	if args.kind != '"' {
		return len(call.fragments) == 0
	}
	part := args.text()
	if len(call.args)+len(part) > geminiCallLimit {
		return false
	}
	call.args = append(call.args, part...)
	if len(call.fragments) == 0 {
		s.pending[choice] = true
	}
	call.fragments = append(call.fragments, geminiFragment{
		event: len(s.events),
		edit:  textEdit{args.at, args.at + len(args.raw), `""`},
	})
	return true
}

func (s *geminiFreeStream) holdOrForward(wire, data []byte) []byte {
	if len(s.pending) == 0 {
		return wire
	}
	if len(s.events) == 0 {
		s.deadline = time.Now().Add(geminiWindowTime)
	}
	s.events = append(s.events, geminiStreamEvent{wire: bytes.Clone(wire), data: data})
	s.size += len(wire)
	return nil
}

func (s *geminiFreeStream) finishCall(call *geminiStreamCall) {
	args, changed := geminiArguments(string(call.args), call.paths, false)
	if !changed {
		return
	}
	for i, frag := range call.fragments {
		if i == len(call.fragments)-1 {
			frag.edit.text = string(geminiQuote(args))
		}
		event := &s.events[frag.event]
		event.edits = append(event.edits, frag.edit)
	}
}

func (s *geminiFreeStream) write(chunk []byte) []byte {
	if s.disabled {
		return chunk
	}
	start := max(0, len(s.tail)-3)
	s.tail = append(s.tail, chunk...)
	// 只搜索新增字节和可能跨分片的分隔符，避免反复扫描很长的未完成事件。
	suffix := s.tail[start:]
	end := 0
	for _, separator := range [][]byte{[]byte("\n\n"), []byte("\n\r\n")} {
		if at := bytes.LastIndex(suffix, separator); at >= 0 {
			end = max(end, start+at+len(separator))
		}
	}
	var out []byte
	if end != 0 {
		// event 内可触发降级。先分离尾部，确保它在本批所有完整事件之后输出。
		input := s.tail
		s.tail = nil
		var rest int
		out, rest = rewriteEvents(input[:end], s.event)
		s.tail = input[rest:]
	}
	if s.disabled || s.size+len(s.tail) > geminiWindowLimit {
		out = append(out, s.release(false)...)
	}
	return out
}

type geminiRead struct {
	chunk []byte
	err   error
}

// streamGeminiFree 只有读上游在后台执行。主循环负责写出、统计读取错误和超时释放。
func streamGeminiFree(ctx context.Context, cancel context.CancelFunc, w http.ResponseWriter, body io.ReadCloser, tools geminiFreeTools, send func([]byte) bool) {
	reads := make(chan geminiRead)
	done := make(chan struct{})
	stop := make(chan struct{})
	go func() {
		defer close(done)
		// 无缓冲通道保证主循环接收下一块之前已处理上一块，两块缓冲轮流使用。
		var buffers [2][writeChunkSize]byte
		for slot := 0; ; slot ^= 1 {
			buffer := buffers[slot][:]
			n, err := body.Read(buffer)
			select {
			case reads <- geminiRead{buffer[:n], err}:
			case <-stop:
				return
			}
			if err != nil {
				return
			}
		}
	}()
	defer func() {
		close(stop)
		cancel()
		_ = body.Close()
		<-done
	}()

	state := geminiFreeStream{tools: tools, calls: make(map[geminiCallKey]*geminiStreamCall), pending: make(map[int64]bool)}
	timer := time.NewTimer(geminiWindowTime)
	timer.Stop()
	defer timer.Stop()
	var armed time.Time
	var timeout <-chan time.Time
	for {
		if state.deadline != armed {
			timer.Stop()
			armed, timeout = state.deadline, nil
			if !armed.IsZero() {
				timer.Reset(time.Until(armed))
				timeout = timer.C
			}
		}
		select {
		case <-ctx.Done():
			send(state.release(false))
			return
		case <-timeout:
			if !send(state.release(false)) {
				return
			}
		case read := <-reads:
			broken := read.err != nil && !errors.Is(read.err, io.EOF)
			if broken {
				markFailure(w, failureNetwork)
			}
			if broken || (!armed.IsZero() && !time.Now().Before(armed)) {
				if !send(state.release(false)) {
					return
				}
			}
			if !send(state.write(read.chunk)) {
				return
			}
			if read.err != nil {
				send(state.release(false))
				return
			}
		}
	}
}
