package copilot

import (
	"bytes"
	"encoding/json"
)

// itemIDOf 记录某个输出项在 response.output_item.added 中的 id 与 type。
type itemIDOf struct {
	id  string
	typ string
}

// itemIDTidy 整理转发的 Responses SSE 流中的输出项 id。
// Copilot 上游在同一输出项的每个事件里都换一个新 id，客户端（如 Codex）按 added 的 id 开始、按 done 的 id 结束，
// 会导致消息重复、web search 一直处于开始状态。这里把同一 output_index 的 id 统一改回 added 时的 id；
// 事件完整且 id 一致的流逐字节透传。零值可直接使用。
type itemIDTidy struct {
	buf         []byte
	passthrough bool
	ends        responseEnds
	ids         map[int64]itemIDOf    // output_index → 添加时的 id 与 type
	restore     *responseToolRestorer // 可选，与 id 统一共用一次事件切分
}

// write 追加上游字节，返回其中已完整的事件（可能经过改写）；不完整的部分留待后续。
func (t *itemIDTidy) write(b []byte) []byte {
	return t.writeLimit(b, 64<<20)
}

func (t *itemIDTidy) writeLimit(b []byte, limit int) []byte {
	if t.passthrough {
		return b
	}
	// 只扫描新增字节及可能横跨两次读取的分隔符。
	start := max(0, len(t.buf)-2)
	t.buf = append(t.buf, b...)
	if len(t.buf) > limit {
		raw := t.buf
		*t = itemIDTidy{passthrough: true}
		return raw
	}
	out, rest := rewriteFrom(t.buf, start, t.event)
	if rest == 0 {
		return nil
	}
	t.buf = append(t.buf[:0], t.buf[rest:]...)
	return out
}

// rewriteEvents 把 buf 中已完整的 SSE 事件（以空行结束，行尾为 LF 或 CRLF）依次交给 rewrite，返回改写结果的拼接，
// 以及 buf 中未处理的部分（不完整的尾部）的起点。rewrite 返回的字节会被复制，不必与 buf 分离；返回空表示丢弃该事件。
func rewriteEvents(buf []byte, rewrite func(ev []byte) []byte) (out []byte, rest int) {
	return rewriteFrom(buf, 0, rewrite)
}

func rewriteFrom(buf []byte, start int, rewrite func([]byte) []byte) (out []byte, rest int) {
	for i := start; i < len(buf); i++ {
		if buf[i] != '\n' {
			continue
		}
		end := 0
		if i+1 < len(buf) && buf[i+1] == '\n' {
			end = i + 2
		} else if i+2 < len(buf) && buf[i+1] == '\r' && buf[i+2] == '\n' {
			end = i + 3
		}
		if end == 0 {
			continue
		}
		out = append(out, rewrite(buf[rest:end])...)
		rest = end
		i = end - 1
	}
	return out, rest
}

// flush 原样返回剩余的不完整字节并清空缓冲。
func (t *itemIDTidy) flush() []byte {
	rest := t.buf
	t.buf = nil
	return rest
}

// eventData 按 SSE 规则取出事件的 data 行内容，多行以 "\n" 连接。
func eventData(ev []byte) []byte {
	var out []byte
	seen := false
	for line := range bytes.SplitSeq(ev, []byte("\n")) {
		line = bytes.TrimRight(line, "\r")
		if rest, ok := bytes.CutPrefix(line, []byte("data:")); ok {
			if seen {
				out = append(out, '\n')
			}
			seen = true
			out = append(out, bytes.TrimPrefix(rest, []byte(" "))...)
		}
	}
	return out
}

// withData 用新的 data 重建事件：第一条 data 行替换为新内容并保留其行尾，其余 data 行删除，其他行不变。
func withData(ev, data []byte) []byte {
	// 拼接过多行的 JSON 要先压成一行，否则后续行将丢失 data 前缀。
	if bytes.IndexByte(data, '\n') >= 0 {
		var compact bytes.Buffer
		if json.Compact(&compact, data) != nil {
			return ev
		}
		data = compact.Bytes()
	}
	var out []byte
	replaced := false
	for line := range bytes.SplitAfterSeq(ev, []byte("\n")) {
		body := bytes.TrimRight(line, "\r\n")
		if !bytes.HasPrefix(body, []byte("data:")) {
			out = append(out, line...)
			continue
		}
		if replaced {
			continue
		}
		replaced = true
		out = append(out, "data: "...)
		out = append(out, data...)
		out = append(out, line[len(body):]...)
	}
	return out
}

// rawString 把原始 JSON 解析为字符串；不是字符串时 ok 为 false。
func rawString(raw json.RawMessage) (string, bool) {
	var s string
	if len(raw) == 0 || json.Unmarshal(raw, &s) != nil {
		return "", false
	}
	return s, true
}

// itemFields 是输出项中参与比较的字段。
type itemFields struct {
	ID   json.RawMessage `json:"id"`
	Type json.RawMessage `json:"type"`
}

// parseItem 解析输出项的 id 与 type；不是对象时两者都不存在。
func parseItem(raw json.RawMessage) (id string, hasID bool, typ string) {
	var item itemFields
	if len(raw) == 0 || json.Unmarshal(raw, &item) != nil {
		return "", false, ""
	}
	id, hasID = rawString(item.ID)
	typ, _ = rawString(item.Type)
	return id, hasID, typ
}

type responseFrame struct {
	Type        json.RawMessage `json:"type"`
	OutputIndex json.RawMessage `json:"output_index"`
	ItemID      json.RawMessage `json:"item_id"`
	Item        json.RawMessage `json:"item"`
	Response    json.RawMessage `json:"response"`
}

// 补齐遗漏的结束事件后，原事件和补出的事件一起经过工具还原与 id 统一。
func (t *itemIDTidy) event(ev []byte) []byte {
	data := eventData(ev)
	var head responseFrame
	if len(data) == 0 || json.Unmarshal(data, &head) != nil {
		return ev
	}
	extra, moved := t.ends.observe(ev, data, head)
	if len(extra) == 0 {
		return t.normalize(ev, data, head)
	}
	prefix, _ := rewriteEvents(extra, t.normalizeEvent)
	if moved != nil {
		ev, data = withData(ev, moved), moved
	}
	return append(prefix, t.normalize(ev, data, head)...)
}

func (t *itemIDTidy) normalizeEvent(ev []byte) []byte {
	data := eventData(ev)
	var head responseFrame
	if json.Unmarshal(data, &head) != nil {
		return ev
	}
	return t.normalize(ev, data, head)
}

func (t *itemIDTidy) normalize(ev, data []byte, head responseFrame) []byte {
	if t.restore != nil {
		next := t.restore.event(ev)
		if len(next) == 0 {
			return nil
		}
		if !bytes.Equal(next, ev) {
			ev, data, head = next, eventData(next), responseFrame{}
			if json.Unmarshal(data, &head) != nil {
				return ev
			}
		}
	}
	typ, _ := rawString(head.Type)
	index, hasIndex := rawInt(head.OutputIndex)
	itemID, hasItemID, itemType := parseItem(head.Item)

	switch typ {
	case "response.output_item.added":
		if hasItemID && itemID != "" && hasIndex && len(t.ids) < maxResponseItems && len(itemID) <= maxResponseIDBytes && len(itemType) <= 256 {
			if t.ids == nil {
				t.ids = map[int64]itemIDOf{}
			}
			t.ids[index] = itemIDOf{id: itemID, typ: itemType}
		}
		return ev
	case "response.completed", "response.incomplete", "response.failed":
		return t.summary(ev, data, head.Response)
	}

	if !hasIndex {
		return ev
	}
	known, ok := t.ids[index]
	if !ok {
		return ev
	}
	topID, hasTopID := rawString(head.ItemID)
	needTop := hasTopID && topID != known.id
	needItem := hasItemID && itemID != known.id && (known.typ == "" || itemType == known.typ)
	if !needTop && !needItem {
		return ev
	}
	m, ok := decodeObject(data)
	if !ok {
		return ev
	}
	if needTop {
		m["item_id"] = known.id
	}
	if needItem {
		if item, ok := m["item"].(map[string]any); ok {
			item["id"] = known.id
		}
	}
	return encodeEvent(ev, m)
}

// summary 整理 completed/incomplete/failed 事件中 response.output 各项的 id。
func (t *itemIDTidy) summary(ev, data []byte, response json.RawMessage) []byte {
	var resp struct {
		Output []json.RawMessage `json:"output"`
	}
	if len(response) == 0 || json.Unmarshal(response, &resp) != nil {
		return ev
	}
	fix := map[int]string{}
	for i, raw := range resp.Output {
		known, ok := t.ids[int64(i)]
		if !ok {
			continue
		}
		id, hasID, typ := parseItem(raw)
		if hasID && id != known.id && (known.typ == "" || typ == known.typ) {
			fix[i] = known.id
		}
	}
	if len(fix) == 0 {
		return ev
	}
	m, ok := decodeObject(data)
	if !ok {
		return ev
	}
	r, _ := m["response"].(map[string]any)
	output, _ := r["output"].([]any)
	for i, id := range fix {
		if i < len(output) {
			if item, ok := output[i].(map[string]any); ok {
				item["id"] = id
			}
		}
	}
	return encodeEvent(ev, m)
}

// decodeObject 以 UseNumber 解码 JSON 对象，保留数字原有写法。
func decodeObject(data []byte) (map[string]any, bool) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var m map[string]any
	if dec.Decode(&m) != nil || m == nil {
		return nil, false
	}
	return m, true
}

// encodeEvent 重新编码 data（不转义 HTML 字符）并写回事件；编码失败时原样返回。
func encodeEvent(ev []byte, m map[string]any) []byte {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if enc.Encode(m) != nil {
		return append([]byte(nil), ev...)
	}
	return withData(ev, bytes.TrimRight(b.Bytes(), "\n"))
}
