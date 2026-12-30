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
	name            string
	paths           *geminiFreePath
	args            []byte
	fragments       []geminiFragment
	choice          int64
	depth           int
	quoted, escaped bool
}

// whole 只扫描本次新增的参数，避免逐片重读长参数。引号内的括号不结束对象。
func (c *geminiStreamCall) whole(part string) bool {
	for i := 0; i < len(part); i++ {
		b := part[i]
		switch {
		case c.escaped:
			c.escaped = false
		case c.quoted:
			c.escaped, c.quoted = b == '\\', b != '"'
		case b == '"':
			c.quoted = true
		case b == '{' || b == '[':
			c.depth++
		case b == '}' || b == ']':
			c.depth--
			if c.depth == 0 {
				// finishCall 会校验完整 JSON，畸形实参仍原样发送。
				return true
			}
		}
	}
	return false
}

type geminiStreamEvent struct {
	wire, data []byte
	edits      []textEdit
}

type geminiPosition struct {
	index int64
	id    string
}

type geminiFreeStream struct {
	positions map[geminiCallKey]geminiPosition
	used      map[geminiCallKey]bool
	next      map[int64]int64
	tools     geminiFreeTools
	calls     map[geminiCallKey]*geminiStreamCall
	pending   map[int64]int
	events    []geminiStreamEvent
	size      int
	tail      []byte
	deadline  time.Time
	disabled  bool
}

// release 提交已完成的窗口，或逐字节释放窗口及尚未成帧的尾部并关闭适配。
func (s *geminiFreeStream) release(commit bool) []byte {
	var out []byte
	for _, event := range s.events {
		wire := event.wire
		if commit && len(event.edits) != 0 {
			data, _ := applyEdits(event.data, event.edits)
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
		return s.holdOrForward(wire, nil, nil)
	}

	root := parseJSONTree(data)
	finished := make(map[int64]bool)
	var ready []*geminiStreamCall
	var edits []textEdit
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
					if !s.fragment(index, call, &ready, &edits) {
						return append(s.release(false), wire...)
					}
				}
			}
			reason := geminiString(choice.get("finish_reason"))
			if s.pending[index] > 0 {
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

	out := s.holdOrForward(wire, data, edits)
	// 末片所在事件入队后就还原这一调用，无需等到 choice 结束。
	for _, call := range ready {
		s.finishCall(call)
		s.pending[call.choice]--
		if s.pending[call.choice] == 0 {
			delete(s.pending, call.choice)
		}
	}
	if len(finished) == 0 && len(ready) == 0 {
		return out
	}
	if len(finished) > 0 {
		for key, call := range s.calls {
			if finished[key.choice] {
				s.finishCall(call)
				delete(s.calls, key)
			}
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

// 同一个 choice 内，有的上游给不同调用一直发 index:0。只有带函数名的新 ID
// 才另起调用，后续没有名称的参数片段沿用最近的映射。正常流保留原索引。
func (s *geminiFreeStream) position(choice, index int64, id string, named bool) (int64, bool) {
	if s.positions == nil {
		s.positions = map[geminiCallKey]geminiPosition{}
		s.used = map[geminiCallKey]bool{}
		s.next = map[int64]int64{}
	}
	key := geminiCallKey{choice, index}
	pos, ok := s.positions[key]
	if !ok || named && id != "" && pos.id != "" && id != pos.id {
		if len(s.used) >= maxResponseItems || len(id) > maxResponseIDBytes {
			return 0, false
		}
		if s.used[key] {
			index = s.next[choice]
			for s.used[geminiCallKey{choice, index}] {
				index++
			}
			s.next[choice] = index + 1
		}
		pos = geminiPosition{index, id}
		s.used[geminiCallKey{choice, index}] = true
		s.positions[key] = pos
	} else if pos.id == "" && id != "" && len(id) <= maxResponseIDBytes {
		pos.id = id
		s.positions[key] = pos
	}
	return pos.index, true
}

func (s *geminiFreeStream) fragment(choice int64, node *jsonNode, ready *[]*geminiStreamCall, edits *[]textEdit) bool {
	index, ok := geminiStreamIndex(node.get("index"))
	if !ok {
		return true
	}
	fn := node.get("function")
	name := geminiString(fn.get("name"))
	mapped, ok := s.position(choice, index, geminiString(node.get("id")), name != "")
	if !ok {
		return false
	}
	if mapped != index {
		v := node.get("index")
		*edits = append(*edits, textEdit{v.at, v.at + len(v.raw), strconv.FormatInt(mapped, 10)})
	}
	key := geminiCallKey{choice, mapped}
	call := s.calls[key]
	if name != "" {
		paths := s.tools[name]
		if call != nil {
			// 参数开始后出现另一名称，无法可靠归属已缓存的片段。
			if call.name != name && len(call.fragments) != 0 {
				return false
			}
			delete(s.calls, key)
		}
		if paths != nil {
			if call == nil || call.name != name {
				if len(s.calls) >= geminiMaxCalls {
					return false
				}
				call = &geminiStreamCall{name: name, paths: paths, choice: choice}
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
		s.pending[choice]++
	}
	call.fragments = append(call.fragments, geminiFragment{
		event: len(s.events),
		edit:  textEdit{args.at, args.at + len(args.raw), `""`},
	})
	if call.whole(part) {
		*ready = append(*ready, call)
		delete(s.calls, key)
	}
	return true
}

func (s *geminiFreeStream) holdOrForward(wire, data []byte, edits []textEdit) []byte {
	if len(s.pending) == 0 {
		if out, changed := applyEdits(data, edits); changed {
			return withData(wire, out)
		}
		return wire
	}
	if len(s.events) == 0 {
		s.deadline = time.Now().Add(geminiWindowTime)
	}
	s.events = append(s.events, geminiStreamEvent{wire: bytes.Clone(wire), data: data, edits: edits})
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

	state := geminiFreeStream{tools: tools, calls: make(map[geminiCallKey]*geminiStreamCall), pending: make(map[int64]int)}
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
