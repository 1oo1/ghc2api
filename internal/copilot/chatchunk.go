package copilot

import (
	"bytes"
	"encoding/json"
)

// Chat 的部分 SSE 数据缺少严格客户端必需的 object。完整的单行立即发出，跨行的 JSON 等到空行再检查。
// 超长行或跨行片段直接透传，避免上游一直不换行时无界缓冲。
const maxChatLine = 1 << 20

type chatChunkStream struct {
	tail     []byte
	scanned  int // 跨行 JSON 已读完整行的长度
	skipping bool
}

func (s *chatChunkStream) write(b []byte) []byte {
	owned := len(s.tail) != 0
	if owned {
		if len(s.tail)+len(b) <= maxChatLine && bytes.IndexByte(b, '\n') < 0 {
			s.tail = append(s.tail, b...)
			return nil
		}
		b = append(s.tail, b...)
		s.tail = nil
	}
	var edits []textEdit
	at, next := 0, s.scanned
	for {
		n := bytes.IndexByte(b[next:], '\n')
		if n < 0 {
			break
		}
		end := next + n
		if !s.skipping && end-at <= maxChatLine {
			data := b[at:end]
			multiline := next != at
			if multiline && n != 0 && !(n == 1 && b[next] == '\r') {
				next = end + 1
				continue
			}
			pos, more := chunkObjectPosition(data, multiline)
			if more {
				next = end + 1
				continue
			}
			if pos >= 0 {
				edits = append(edits, textEdit{at + pos, at + pos, `"object":"chat.completion.chunk",`})
			}
		}
		s.skipping = false
		at, next = end+1, end+1
	}
	s.scanned = next - at
	if s.skipping || len(b)-at > maxChatLine {
		s.skipping = next < len(b)
		s.scanned = 0
		at = len(b)
	} else if owned && at < len(b) {
		s.tail = b[at:]
	} else if at < len(b) {
		s.tail = append(s.tail, b[at:]...)
	}
	out, _ := applyEdits(b[:at], edits)
	return out
}

// 已有 object（含 null）及非 chunk 数据原样通过。
func chunkObjectPosition(lines []byte, multiline bool) (pos int, more bool) {
	if !bytes.HasPrefix(lines, []byte("data:")) {
		return -1, false
	}
	at := skipJSONSpace(lines, len("data:"))
	if at == len(lines) || lines[at] != '{' {
		return -1, false
	}
	data := lines[at:]
	if multiline {
		data = eventData(lines)
	}
	if !json.Valid(data) {
		return -1, !multiline
	}
	var object, choices bool
	eachJSONMember(data, func(key, value []byte, _ int) {
		var name [7]byte
		switch string(decodeASCIIString(key, name[:])) {
		case "object":
			object = true
		case "choices":
			choices = firstByte(value) == '['
		}
	})
	if !object && choices {
		return at + 1, false
	}
	return -1, false
}
