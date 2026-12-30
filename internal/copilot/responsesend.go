package copilot

// 有些 Responses 流只发了 added 和增量，或只在最终 output 里列出工具调用。
// 客户端依赖 output_item.done 执行调用。仅当上游明确完成且内容完整时才补事件。

import (
	"bytes"
	"encoding/json"
	"maps"
	"math"
	"strconv"
	"strings"
)

const (
	maxResponseItems      = 4096
	maxResponseIDBytes    = 4096
	maxOpenResponseBytes  = 16 << 20
	maxExtraResponseBytes = 32 << 20
)

type responseEnds struct {
	stopped, message, call bool
	byIndex                map[int64]*pendingOutput
	byID                   map[string]*pendingOutput
	calls                  map[string]bool
	order                  []*pendingOutput
	used                   map[int64]bool
	last                   int64
	held, parts            int
}

type responseObject map[string]json.RawMessage

func (obj responseObject) str(key string) string {
	s, _ := stringValue(obj[key])
	return s
}

type pendingOutput struct {
	index      int64
	id, kind   string
	item       responseObject
	args       []byte
	argsDone   bool
	parts      map[int64]*pendingPart
	order      []*pendingPart
	held, slot int
}

type pendingPart struct {
	index                 int64
	kind                  string
	added, textDone, done bool
	text                  []byte
	part                  responseObject
}

func (e *responseEnds) stop() {
	*e = responseEnds{stopped: true}
}

func (e *responseEnds) use(index int64) {
	if index < 0 {
		return
	}
	if e.used == nil {
		e.used = make(map[int64]bool)
	}
	e.used[index] = true
	e.last = max(index, e.last)
}

func (e *responseEnds) observe(ev, data []byte, h responseFrame) (extra, moved []byte) {
	if e.stopped {
		return
	}
	typ, _ := stringValue(h.Type)
	callFragment := false
	switch typ {
	case "response.completed":
		defer e.stop()
		return e.complete(ev, data, h.Response)
	case "response.failed", "response.incomplete", "response.cancelled", "error", "response.error":
		e.stop()
		return
	case "response.output_text.delta", "response.output_text.done", "response.refusal.delta", "response.refusal.done":
		e.message = true
	case "response.function_call_arguments.delta", "response.function_call_arguments.done", "response.custom_tool_call_input.delta", "response.custom_tool_call_input.done":
		e.call, callFragment = true, true
	case "response.output_item.added", "response.output_item.done", "response.content_part.added", "response.content_part.done":
	default:
		return
	}
	index, ok := rawInt(h.OutputIndex)
	if !ok {
		index = -1
	}
	id, _ := stringValue(h.ItemID)
	itemEvent := typ == "response.output_item.added" || typ == "response.output_item.done"
	var kind string
	if itemEvent {
		id, _, kind = parseItem(h.Item)
		e.message = e.message || kind == "message"
		e.call = e.call || kind == "function_call" || kind == "custom_tool_call"
		e.use(index)
		if len(e.used) > maxResponseItems {
			e.stop()
			return
		}
	}
	it := e.byIndex[index]
	if byID := e.byID[id]; it == nil && byID != nil && (index < 0 || byID.index < 0) {
		it = byID
	}
	// 两个项目共用一个调用标识时，无法安全地把汇总里的调用归给其中之一。
	if itemEvent && (kind == "function_call" || kind == "custom_tool_call") && (typ == "response.output_item.added" || it == nil) {
		if call, ok := stringValue(lastJSONMember(h.Item, "call_id").value); ok && call != "" {
			if e.calls[call] || len(e.calls) >= maxResponseItems || len(call) > maxResponseIDBytes {
				e.stop()
				return
			}
			if e.calls == nil {
				e.calls = map[string]bool{}
			}
			e.calls[call] = true
		}
	}
	switch typ {
	case "response.output_item.added":
		if len(e.order) >= maxResponseItems || it != nil || id != "" && e.byID[id] != nil || len(id) > maxResponseIDBytes || len(h.Item)+e.held > maxOpenResponseBytes {
			// 同一位置同时出现两个项目时，无法确定后续增量属于谁。
			e.stop()
			return
		}
		if kind == "" || index < 0 && id == "" {
			return
		}
		if e.byIndex == nil {
			e.byIndex = make(map[int64]*pendingOutput)
			e.byID = make(map[string]*pendingOutput)
		}
		it = &pendingOutput{index: index, id: id, kind: kind, item: objectFields(h.Item), slot: len(e.order), held: len(h.Item)}
		if index >= 0 {
			e.byIndex[index] = it
		}
		if id != "" {
			e.byID[id] = it
		}
		e.order = append(e.order, it)
		e.held += it.held
		key, _ := callEvent(kind)
		if key != "" {
			it.args = []byte(it.item.str(key))
		}
	case "response.output_item.done":
		if it != nil {
			delete(e.byIndex, it.index)
			delete(e.byID, it.id)
			e.order[it.slot] = nil
			e.held -= it.held
			e.parts -= len(it.order)
		}
	default:
		if it == nil {
			return
		}
		if e.held+len(data) > maxOpenResponseBytes {
			e.stop()
			return
		}
		e.held += len(data)
		it.held += len(data)
		if it.kind == "message" && !callFragment {
			n := len(it.order)
			it.recordPart(typ, data)
			e.parts += len(it.order) - n
			if e.parts > maxResponseItems {
				e.stop()
			}
		} else if key, event := callEvent(it.kind); key != "" && strings.HasPrefix(typ, "response."+event+".") {
			if strings.HasSuffix(typ, ".done") {
				if v, ok := stringValue(lastJSONMember(data, key).value); ok {
					it.args, it.argsDone = []byte(v), true
				}
			} else if v, ok := stringValue(lastJSONMember(data, "delta").value); ok {
				if it.argsDone && v != "" {
					e.stop()
					return
				}
				it.args = append(it.args, v...)
			}
		}
	}
	return
}

func callEvent(kind string) (key, event string) {
	switch kind {
	case "function_call":
		return "arguments", "function_call_arguments"
	case "custom_tool_call":
		return "input", "custom_tool_call_input"
	}
	return "", ""
}

func partText(kind string) string {
	if kind == "refusal" {
		return "refusal"
	}
	return "text"
}

func (it *pendingOutput) recordPart(typ string, data []byte) {
	index, _ := rawInt(lastJSONMember(data, "content_index").value)
	if it.parts == nil {
		it.parts = map[int64]*pendingPart{}
	}
	p := it.parts[index]
	if p == nil {
		p = &pendingPart{index: index, kind: "output_text"}
		it.order = append(it.order, p)
		it.parts[index] = p
	}
	if strings.HasPrefix(typ, "response.refusal.") {
		p.kind = "refusal"
	}
	switch typ {
	case "response.content_part.added", "response.content_part.done":
		p.part = objectFields(lastJSONMember(data, "part").value)
		if kind := p.part.str("type"); kind != "" {
			p.kind = kind
		}
		if typ == "response.content_part.added" {
			p.added = true
		} else {
			p.done = true
		}
		if v, ok := stringValue(p.part[partText(p.kind)]); ok {
			p.text = []byte(v)
		}
	case "response.output_text.done", "response.refusal.done":
		p.textDone = true
		if v, ok := stringValue(lastJSONMember(data, partText(p.kind)).value); ok {
			p.text = []byte(v)
		}
	default:
		v, _ := stringValue(lastJSONMember(data, "delta").value)
		p.text = append(p.text, v...)
	}
}

// 响应中的索引可能稀疏，甚至只有 id。只接受唯一匹配或同位置、同类型、同 call_id 的项。
type listedOutput struct {
	items      []responseObject
	ids, calls map[string]int
}

func indexResponse(raw []byte) *listedOutput {
	l := &listedOutput{ids: map[string]int{}, calls: map[string]int{}}
	add := func(m map[string]int, s string) {
		if s == "" {
			return
		}
		if _, ok := m[s]; ok {
			m[s] = -1
		} else {
			m[s] = len(l.items)
		}
	}
	eachArrayValueAt(raw, func(v []byte, _ int) bool {
		item := responseObject(objectFields(v))
		add(l.ids, item.str("id"))
		add(l.calls, item.str("call_id"))
		l.items = append(l.items, item)
		return len(l.items) <= maxResponseItems
	})
	return l
}

func (l *listedOutput) find(it *pendingOutput) responseObject {
	call := it.item.str("call_id")
	at := it.index
	if i, ok := l.calls[call]; ok && i >= 0 {
		at = int64(i)
	} else if i, ok := l.ids[it.id]; ok && i >= 0 {
		at = int64(i)
	}
	if at < 0 || at >= int64(len(l.items)) {
		return nil
	}
	m := l.items[at]
	if m.str("type") != it.kind || m.str("call_id") != call {
		return nil
	}
	l.items[at] = nil // 一个汇总项至多结束一个项目。
	return m
}

func (e *responseEnds) complete(ev, data, raw []byte) ([]byte, []byte) {
	if len(raw) > maxOpenResponseBytes || firstByte(raw) != '{' {
		return nil, nil
	}
	if len(e.byIndex)+len(e.byID) == 0 && e.message && e.call {
		return nil, nil
	}
	status := lastJSONMember(raw, "status").value
	if len(status) > 0 && string(status) != `"completed"` {
		return nil, nil
	}
	for _, key := range []string{"error", "incomplete_details"} {
		if v := lastJSONMember(raw, key).value; len(v) > 0 && string(v) != "null" {
			return nil, nil
		}
	}
	list := indexResponse(lastJSONMember(raw, "output").value)
	if len(list.items) > maxResponseItems {
		return nil, nil
	}
	out := responseEvents{eol: "\n", named: bytes.HasPrefix(ev, []byte("event:"))}
	if bytes.HasSuffix(ev, []byte("\r\n\r\n")) {
		out.eol = "\r\n"
	}
	seq := lastJSONMember(data, "sequence_number")
	out.next, out.numbered = rawInt(seq.value)
	for _, it := range e.order {
		if out.failed {
			return nil, nil
		}
		if it == nil {
			continue
		}
		if st := it.item.str("status"); st != "" && st != "in_progress" && st != "completed" {
			continue
		}
		m := list.find(it)
		if st := m.str("status"); st != "" && st != "completed" {
			continue
		}
		switch it.kind {
		case "function_call", "custom_tool_call":
			it.endCall(&out, m)
		case "message":
			it.endMessage(&out, m)
		default:
			if m != nil {
				out.item("done", it.index, m)
			}
		}
	}
	// 汇总有时还列出流里完全没出现的一类输出。已有同类事件时不能重复执行工具。
	seen := map[string]bool{}
	for i, m := range list.items {
		if out.failed {
			return nil, nil
		}
		if st := m.str("status"); st != "" && st != "completed" {
			continue
		}
		at := int64(i)
		if e.used[at] {
			if e.last == math.MaxInt64 {
				return nil, nil
			}
			at = e.last + 1
		}
		it := pendingOutput{index: at, kind: m.str("type"), id: m.str("id")}
		if len(it.id) > maxResponseIDBytes {
			continue
		}
		switch it.kind {
		case "message":
			if e.message || !it.listMessage(&out, m) {
				continue
			}
		case "function_call", "custom_tool_call":
			call := m.str("call_id")
			if e.call || call == "" || seen[call] || m.str("name") == "" || !it.endCall(&out, m) {
				continue
			}
			seen[call] = true
		default:
			continue
		}
		e.use(at)
	}
	if out.failed || len(out.buf) == 0 {
		return nil, nil
	}
	if !out.numbered {
		return out.buf, nil
	}
	moved := append([]byte(nil), data[:seq.valueAt]...)
	moved = strconv.AppendInt(moved, out.next, 10)
	moved = append(moved, data[seq.valueAt+len(seq.value):]...)
	return out.buf, moved
}

// item 为空表示首次在汇总里出现，还需要补 added 与 delta。
func (it *pendingOutput) endCall(out *responseEvents, m responseObject) bool {
	key, event := callEvent(it.kind)
	v, listed := stringValue(m[key])
	if !listed {
		if it.item == nil || it.kind == "custom_tool_call" && !it.argsDone {
			return false
		}
		v = string(it.args)
		m = maps.Clone(it.item)
		m[key], m["status"] = quoteJSON(v), quoteJSON("completed")
	}
	if it.kind == "function_call" {
		if firstByte([]byte(v)) != '{' || !json.Valid([]byte(v)) {
			return false
		}
	} else if !it.argsDone && m.str("status") != "completed" {
		return false
	}
	if it.item == nil {
		out.begin(it.index, m, key, `""`)
		out.emit(event+".delta", it.index, it.id, map[string]any{"delta": v})
	}
	if !it.argsDone {
		out.emit(event+".done", it.index, it.id, map[string]any{key: v})
	}
	out.item("done", it.index, m)
	return true
}

func (it *pendingOutput) endMessage(out *responseEvents, m responseObject) {
	if m == nil && len(it.order) == 0 {
		return
	}
	var content []responseObject
	if m != nil {
		content = indexResponse(m["content"]).items
		for i, p := range it.order {
			if i >= len(content) || p.kind != content[i].str("type") || len(p.text) > 0 && string(p.text) != content[i].str(partText(p.kind)) {
				m = nil
				break
			}
		}
	}
	if m == nil {
		content = nil
		for _, p := range it.order {
			part := p.part
			if part == nil {
				part = responseObject{"type": quoteJSON(p.kind)}
			}
			if p.kind == "output_text" && part["annotations"] == nil {
				part["annotations"] = json.RawMessage("[]")
			}
			part[partText(p.kind)] = quoteJSON(string(p.text))
			content = append(content, part)
		}
		m = maps.Clone(it.item)
		m["content"], _ = marshalLiteral(content)
		m["status"] = quoteJSON("completed")
	}
	for i, p := range it.order {
		if !p.textDone {
			out.text(it, p.index, content[i], false)
		}
		if p.added && !p.done {
			out.part("done", it, p.index, content[i])
		}
	}
	out.item("done", it.index, m)
}

func (it *pendingOutput) listMessage(out *responseEvents, m responseObject) bool {
	parts := indexResponse(m["content"]).items
	began := false
	for i, p := range parts {
		kind := p.str("type")
		if kind != "refusal" && kind != "output_text" {
			continue
		}
		key := partText(kind)
		if p.str(key) == "" {
			continue
		}
		if !began {
			out.begin(it.index, m, "content", "[]")
			began = true
		}
		empty := maps.Clone(p)
		empty[key] = quoteJSON("")
		out.part("added", it, int64(i), empty)
		out.text(it, int64(i), p, true)
		out.part("done", it, int64(i), p)
	}
	if began {
		out.item("done", it.index, m)
	}
	return began
}

type responseEvents struct {
	buf                     []byte
	eol                     string
	next                    int64
	named, numbered, failed bool
}

func (o *responseEvents) begin(at int64, m responseObject, key, empty string) {
	added := maps.Clone(m)
	added[key], added["status"] = json.RawMessage(empty), quoteJSON("in_progress")
	o.item("added", at, added)
}

func (o *responseEvents) item(event string, at int64, m responseObject) {
	o.emit("output_item."+event, at, "", map[string]any{"item": m})
}

func (o *responseEvents) part(event string, it *pendingOutput, at int64, p responseObject) {
	o.emit("content_part."+event, it.index, it.id, map[string]any{"content_index": at, "part": p})
}

func (o *responseEvents) text(it *pendingOutput, at int64, p responseObject, delta bool) {
	kind := p.str("type")
	if kind != "output_text" && kind != "refusal" {
		return
	}
	key := partText(kind)
	fields := map[string]any{"content_index": at}
	if kind == "output_text" {
		fields["logprobs"] = []any{}
	}
	if delta {
		fields["delta"] = p[key]
		o.emit(kind+".delta", it.index, it.id, fields)
		delete(fields, "delta")
	}
	fields[key] = p[key]
	o.emit(kind+".done", it.index, it.id, fields)
}

// 所有新增事件整体提交。超限或序号溢出时，原流不加任何事件。
func (o *responseEvents) emit(event string, at int64, id string, fields map[string]any) {
	if o.failed {
		return
	}
	typ := "response." + event
	fields["type"] = typ
	if at >= 0 {
		fields["output_index"] = at
	}
	if id != "" {
		fields["item_id"] = id
	}
	if o.numbered {
		if o.next == math.MaxInt64 {
			o.failed = true
			return
		}
		fields["sequence_number"] = o.next
		o.next++
	}
	raw, ok := marshalLiteral(fields)
	if !ok || len(o.buf)+len(raw)+128 > maxExtraResponseBytes {
		o.failed = true
		return
	}
	if o.named {
		o.buf = append(o.buf, "event: "+typ+o.eol...)
	}
	o.buf = append(o.buf, "data: "...)
	o.buf = append(o.buf, raw...)
	o.buf = append(o.buf, o.eol+o.eol...)
}
