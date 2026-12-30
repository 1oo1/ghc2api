package copilot

// 本文件把 /responses 的 2xx 回复里模型的调用还原成客户端声明工具时的样子。
// Grok 的请求改写会摊平 namespace 并把自定义工具当作 function 发送；其他模型也可能直接返回这样的 function_call。
// 移植自 magpie 的 internal/gateway/responses.go（callTo、itemPrefix、customInput）、
// custom_tool.go（customStream）与 grok_namespace.go（nsTidy 逐事件改写）。
// 只在请求的调用表 calls 非空时进行（见 handleGeneration、streamResponse），调用表不跨请求共享。

import (
	"bytes"
	"encoding/json"
	"strconv"
	"strings"
	"unicode/utf8"
)

// customInput 是模型对当 function 发的自定义工具的调用里的自由文本：arguments 是 {"input": 字符串} 时取 input；
// 也接受单独的 JSON 字符串、只有一个字符串参数的对象（如 Pi 的 {"code":"…"}）。其他形状保留原文。
func customInput(args string) string {
	raw := []byte(args)
	if str, ok := stringValue(raw); ok {
		return str
	}
	fields := objectFields(raw)
	if str, ok := stringValue(fields["input"]); ok {
		return str
	}
	if len(fields) == 1 {
		for _, v := range fields {
			if str, ok := stringValue(v); ok {
				return str
			}
		}
	}
	return args
}

// customStream 随调用的 arguments 一段一段到来，逐段给出自定义工具的 input：{"input":"…"}（或单独一个 JSON 字符串）里
// input 字符串解码后的文本，即客户端一边读一边看到模型写补丁的 custom_tool_call_input 增量。读不全的转义与字符留给下一段。
// 完成项的 input 仍是整个 arguments 的 customInput；其他形状的 arguments 不输出任何增量。零值可直接使用，每个调用各用一个。
type customStream struct {
	pend  []byte // input 字符串里已读到、还没给出的部分
	depth int
	str   bool   // 在不是 input 的字符串里
	esc   bool   // 在它的反斜杠之后
	key   []byte // 正在读的深度 1 的键，原文
	inKey bool   // 正在读的字符串就是那个键
	want  bool   // 深度 1 上下一个是键
	last  string // 最近一个深度 1 的键
	value bool   // 深度 1 上下一个值是 input 的
	in    bool   // 在 input 字符串里
	over  bool   // input 已给完，或没有 input
}

// feed 读入 arguments 的下一段，返回它给 input 增加的文本。
func (c *customStream) feed(s string) string {
	if c.over {
		return ""
	}
	if c.in {
		c.pend = append(c.pend, s...)
		return c.take()
	}
	for i := 0; i < len(s); i++ {
		b := s[i]
		switch {
		case c.str:
			if c.inKey && len(c.key) <= 6*len("input") { // 目标键最长是逐字符的 Unicode 转义
				c.key = append(c.key, b)
			}
			switch {
			case c.esc:
				c.esc = false
			case b == '\\':
				c.esc = true
			case b == '"':
				c.str = false
				if c.inKey {
					c.inKey = false
					c.last = ""
					_ = json.Unmarshal(append([]byte{'"'}, c.key...), &c.last)
				}
			}
		case b == '"' && (c.depth == 0 || c.depth == 1 && c.value):
			c.in = true
			c.pend = append(c.pend, s[i+1:]...)
			return c.take()
		case b == '"':
			c.str = true
			if c.depth == 1 && c.want {
				c.inKey, c.key, c.want = true, c.key[:0], false
			}
		case b == '{' || b == '[':
			c.depth++
			if c.depth == 1 && b == '{' {
				c.want = true
			}
		case b == '}' || b == ']':
			if c.depth--; c.depth <= 0 {
				c.over = true
				return ""
			}
		case b == ':' && c.depth == 1:
			c.value = c.last == "input"
		case b == ',' && c.depth == 1:
			c.want, c.value = true, false
		case b == ' ' || b == '\t' || b == '\n' || b == '\r':
		case c.depth == 0:
			c.over = true // 不是这里读的 JSON
			return ""
		case c.depth == 1:
			c.value = false // input 不是字符串
		}
	}
	return ""
}

// take 把 input 字符串目前读得全的部分（到它的结束引号为止）解码后返回。
func (c *customStream) take() string {
	n, end := 0, false
scan:
	for n < len(c.pend) {
		switch c.pend[n] {
		case '"':
			end = true
			break scan
		case '\\':
			switch {
			case n+1 >= len(c.pend):
				break scan
			case c.pend[n+1] != 'u':
				n += 2
			case n+6 > len(c.pend):
				break scan
			case !isHighSurrogate(c.pend[n+2 : n+6]):
				n += 6
			case n+8 > len(c.pend):
				break scan
			case c.pend[n+6] != '\\' || c.pend[n+7] != 'u':
				n += 6 // 孤立的一半，按 JSON 的读法读
			case n+12 > len(c.pend):
				break scan // 低半还没到
			default:
				n += 12
			}
		default:
			n++
		}
	}
	// 被切开的字符同样等下一段
	for k := 0; k < utf8.UTFMax-1 && n > 0 && !end && !utf8.Valid(c.pend[:n]); k++ {
		n--
	}
	var text string
	if json.Unmarshal(append(append([]byte{'"'}, c.pend[:n]...), '"'), &text) != nil {
		c.over = true // 不是 JSON 读得了的字符串：以完成项为准
		return ""
	}
	c.pend = c.pend[n:]
	if end {
		c.over, c.pend = true, nil
	}
	return text
}

// isHighSurrogate 报告 \u 转义的四位十六进制数字是否是代理对的前半。
func isHighSurrogate(hex []byte) bool {
	r, err := strconv.ParseUint(string(hex), 16, 16)
	return err == nil && r >= 0xD800 && r < 0xDC00
}

// customItemID 把自定义调用项的 id 的 fc_ 前缀换成 ctc_（OpenAI 认 custom_tool_call 的 id 以 ctc_ 开头，Codex 会把项回放回去）；
// 其他 id 不动。
func customItemID(id string) string {
	if rest, ok := strings.CutPrefix(id, "fc_"); ok {
		return "ctc_" + rest
	}
	return id
}

// responseToolRestorer 还原一个请求的回复里模型对 calls 中工具的调用。SSE 与 JSON 回复都支持：
//   - type 为 function_call 且 name 在 calls 中的项（output_item.added/done 的 item、response.* 事件的 response.output[]、
//     JSON 回复的 output[]）：自定义调用变 custom_tool_call（name 为原名，arguments 换成 input，id 的 fc_ 换成 ctc_，有 namespace 时带上）；
//     namespace 里的 function 还原名字与 namespace，并补上空的 encrypted_function_args（Codex 把没有这个列表的 namespace 调用当作已加密）；
//   - 流式事件按 output_index（缺失时按项 id）关联到 added 里被识别的调用：自定义调用的 function_call_arguments.delta 变 custom_tool_call_input.delta
//     （逐段解码，解码为空的整条丢弃），done 变 custom_tool_call_input.done；namespace 调用的 delta 不动，done 带 name 时还原名字；
//   - 其余事件、非 JSON 数据、错误回复逐字节透传；改写的事件重编码方式同 itemids.go（不转义 HTML、数字原文保留）。
//
// 流式回复与 itemIDTidy 共用事件缓冲，先还原工具再统一 id。
type responseToolRestorer struct {
	calls   grokCalls
	byIndex map[int64]*openToolCall
	byID    map[string]*openToolCall
}

type openToolCall struct {
	call   grokCall
	stream customStream // 自定义调用的 arguments 逐段解码
	index  int64        // -1 表示 added 未给出索引
	id     string       // 上游原始 id，早于 fc_ → ctc_ 改写
}

func newResponseToolRestorer(calls grokCalls) *responseToolRestorer {
	return &responseToolRestorer{calls: calls, byIndex: make(map[int64]*openToolCall), byID: make(map[string]*openToolCall)}
}

// Copilot 有时逐事件更换 id，优先使用索引。某一端缺索引时才按原始 id 关联。
func (r *responseToolRestorer) lookup(index int64, id string) *openToolCall {
	if open := r.byIndex[index]; open != nil {
		return open
	}
	if open := r.byID[id]; open != nil && (index < 0 || open.index < 0) {
		return open
	}
	return nil
}

// 新的 added 可复用之前的索引。结束或替换时同时撤销两个键，避免后续增量误用旧调用。
func (r *responseToolRestorer) track(index int64, id string, call grokCall, add bool) {
	if old := r.lookup(index, id); old != nil {
		delete(r.byIndex, old.index)
		if r.byID[old.id] == old {
			delete(r.byID, old.id)
		}
	}
	if !add || len(id) > maxResponseIDBytes || len(r.byIndex) >= maxResponseItems || len(r.byID) >= maxResponseItems {
		return
	}
	open := &openToolCall{call: call, index: index, id: id}
	if index >= 0 {
		r.byIndex[index] = open
	}
	if id != "" {
		if _, conflict := r.byID[id]; conflict {
			// 两个不同索引共用 id 时，该 id 不能单独用于识别调用。
			delete(r.byID, id)
		} else {
			r.byID[id] = open
		}
	}
}

// event 还原单个完整的 SSE 事件；没有需要改的时原样返回 ev，返回 nil 表示丢弃该事件。
func (r *responseToolRestorer) event(ev []byte) []byte {
	if !bytes.Contains(ev, []byte("function_call")) && !bytes.Contains(ev, []byte("response.output_item.")) {
		return ev
	}
	fields := objectFields(eventData(ev))
	if fields == nil {
		return ev
	}
	typ, _ := stringValue(fields["type"])
	index, hasIndex := rawInt(fields["output_index"])
	if !hasIndex {
		index = -1
	}
	changed, newType := false, ""
	switch typ {
	case "response.output_item.added", "response.output_item.done":
		id, _ := stringValue(lastJSONMember(fields["item"], "id").value)
		item, call, ok := r.restoreItem(fields["item"])
		if ok {
			fields["item"], changed = item, true
		}
		r.track(index, id, call, typ == "response.output_item.added" && ok)
	case "response.function_call_arguments.delta":
		id, _ := stringValue(fields["item_id"])
		open := r.lookup(index, id)
		delta, isString := stringValue(fields["delta"])
		if open == nil || !open.call.Custom || !isString {
			break
		}
		text := open.stream.feed(delta)
		if text == "" {
			return nil
		}
		fields["delta"] = quoteJSON(text)
		changed, newType = true, "response.custom_tool_call_input.delta"
	case "response.function_call_arguments.done":
		id, _ := stringValue(fields["item_id"])
		open := r.lookup(index, id)
		if open == nil {
			break
		}
		if open.call.Custom {
			arguments, _ := stringValue(fields["arguments"])
			delete(fields, "arguments")
			delete(fields, "name")
			fields["input"] = quoteJSON(customInput(arguments))
			changed, newType = true, "response.custom_tool_call_input.done"
		} else if _, hasName := stringValue(fields["name"]); hasName {
			fields["name"], fields["namespace"] = quoteJSON(open.call.Name), quoteJSON(open.call.Namespace)
			if _, has := fields["encrypted_function_args"]; !has {
				fields["encrypted_function_args"] = json.RawMessage("[]")
			}
			changed = true
		}
	}
	if newType != "" {
		fields["type"] = quoteJSON(newType)
		if id, ok := stringValue(fields["item_id"]); ok {
			fields["item_id"] = quoteJSON(customItemID(id))
		}
	}
	if response, ok := r.restoreResponse(fields["response"]); ok {
		fields["response"], changed = response, true
	}
	if !changed {
		return ev
	}
	rewritten, ok := marshalLiteral(fields)
	if !ok {
		return ev
	}
	out := withData(ev, rewritten)
	if newType != "" {
		out = withEventType(out, newType)
	}
	return out
}

// rawInt 把 raw 解码为整数；不是整数时 ok 为 false。
func rawInt(raw json.RawMessage) (n int64, ok bool) {
	ok = len(raw) > 0 && firstByte(raw) != 'n' && json.Unmarshal(raw, &n) == nil
	return n, ok
}

// withEventType 把事件的 event 行（若有）改为 typ，保留行尾；没有 event 行时原样返回。
func withEventType(ev []byte, typ string) []byte {
	var out []byte
	for line := range bytes.SplitAfterSeq(ev, []byte("\n")) {
		body := bytes.TrimRight(line, "\r\n")
		if bytes.HasPrefix(body, []byte("event:")) {
			out = append(out, "event: "...)
			out = append(out, typ...)
			out = append(out, line[len(body):]...)
			continue
		}
		out = append(out, line...)
	}
	return out
}

// restoreItem 还原一个输出项：type 为 function_call 且 name 在 calls 中时返回还原后的项与对应的调用；否则 ok 为 false。
func (r *responseToolRestorer) restoreItem(raw json.RawMessage) (item json.RawMessage, call grokCall, ok bool) {
	fields := objectFields(raw)
	if typ, _ := stringValue(fields["type"]); typ != "function_call" {
		return nil, grokCall{}, false
	}
	if ns, _ := stringValue(fields["namespace"]); ns != "" {
		return nil, grokCall{}, false
	}
	name, _ := stringValue(fields["name"])
	call, ok = r.calls[name]
	if !ok {
		return nil, grokCall{}, false
	}
	if call.Custom {
		// 自定义调用带的是自由文本 input，不是 arguments
		arguments, _ := stringValue(fields["arguments"])
		delete(fields, "arguments")
		fields["type"], fields["name"] = quoteJSON("custom_tool_call"), quoteJSON(call.Name)
		input := ""
		if arguments != "" {
			input = customInput(arguments)
		}
		fields["input"] = quoteJSON(input)
		if call.Namespace != "" {
			fields["namespace"] = quoteJSON(call.Namespace)
		}
		if id, ok := stringValue(fields["id"]); ok {
			fields["id"] = quoteJSON(customItemID(id))
		}
	} else {
		fields["name"], fields["namespace"] = quoteJSON(call.Name), quoteJSON(call.Namespace)
		if _, has := fields["encrypted_function_args"]; !has {
			fields["encrypted_function_args"] = json.RawMessage("[]")
		}
	}
	item, ok = marshalLiteral(fields)
	return item, call, ok
}

// restoreOutput 还原 output 数组 raw 里的每个输出项；raw 不是数组或没有改动时 ok 为 false。
func (r *responseToolRestorer) restoreOutput(raw json.RawMessage) (json.RawMessage, bool) {
	var items []json.RawMessage
	if len(raw) == 0 || json.Unmarshal(raw, &items) != nil {
		return nil, false
	}
	changed := false
	for i, item := range items {
		if restored, _, ok := r.restoreItem(item); ok {
			items[i], changed = restored, true
		}
	}
	if !changed {
		return nil, false
	}
	out, ok := marshalLiteral(items)
	return out, ok
}

// restoreResponse 还原 response 对象 raw 的 output；没有改动时 ok 为 false。
func (r *responseToolRestorer) restoreResponse(raw json.RawMessage) (json.RawMessage, bool) {
	fields := objectFields(raw)
	output, ok := r.restoreOutput(fields["output"])
	if !ok {
		return nil, false
	}
	fields["output"] = output
	out, ok := marshalLiteral(fields)
	return out, ok
}

// restoreJSON 还原非流式 JSON 回复 body：顶层 object 为 response 时还原其 output；没有改动或不是这样的回复时 ok 为 false。
func (r *responseToolRestorer) restoreJSON(body []byte) ([]byte, bool) {
	fields := objectFields(body)
	if object, _ := stringValue(fields["object"]); object != "response" {
		return nil, false
	}
	output, ok := r.restoreOutput(fields["output"])
	if !ok {
		return nil, false
	}
	fields["output"] = output
	return marshalLiteral(fields)
}
