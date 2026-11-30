package copilot

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"unicode/utf8"
)

// fitResponsesInput 只修整顶层历史项。调用方已校验 JSON，扫描时沿用同名键的最后一个值。
func fitResponsesInput(body []byte) []byte {
	input := lastJSONMember(body, "input")
	start := arrayBody(input.value)
	if start < 0 {
		return body
	}
	var out []byte
	cursor := 0
	edit := func(from, to int) {
		if out == nil {
			out = make([]byte, 0, len(body))
		}
		out = append(out, body[cursor:input.valueAt+from]...)
		cursor = input.valueAt + to
	}
	removedAt, keptEnd := -1, -1
	for i := skipJSONSpace(input.value, start); input.value[i] != ']'; {
		end := valueEnd(input.value, i)
		item := input.value[i:end]
		kind := lastJSONMember(item, "type").value
		var decoded [5]byte
		if firstByte(kind) == '"' && string(decodeASCIIString(kind, decoded[:])) == "other" {
			if removedAt < 0 {
				removedAt = i
			}
		} else {
			if removedAt >= 0 {
				edit(removedAt, i)
				removedAt = -1
			}
			keptEnd = end
			call := lastJSONMember(item, "call_id")
			if sum, tooLong := longCallIDDigest(call.value); tooLong {
				at := i + call.valueAt
				edit(at, at+len(call.value))
				out = append(out, '"')
				out = hex.AppendEncode(out, sum[:])
				out = append(out, '"')
			}
		}
		i = skipJSONSpace(input.value, end)
		if input.value[i] == ',' {
			i = skipJSONSpace(input.value, i+1)
		}
	}
	if removedAt >= 0 {
		from := removedAt
		if keptEnd >= 0 {
			from = keptEnd
		}
		edit(from, len(input.value)-1)
	}
	if out == nil {
		return body
	}
	return append(out, body[cursor:]...)
}

// longCallIDDigest 对没有转义的 UTF-8 直接散列，避免为大字符串分配解码副本。
func longCallIDDigest(literal []byte) ([sha256.Size]byte, bool) {
	if len(literal) >= 2 && literal[0] == '"' {
		raw := literal[1 : len(literal)-1]
		if bytes.IndexByte(raw, '\\') < 0 && utf8.Valid(raw) {
			if len(raw) > itemIDCap {
				return sha256.Sum256(raw), true
			}
		} else {
			var id string
			if decodeJSONString(literal, &id) && len(id) > itemIDCap {
				return sha256.Sum256([]byte(id)), true
			}
		}
	}
	return [sha256.Size]byte{}, false
}
