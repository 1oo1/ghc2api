package copilot

import (
	"encoding/hex"
	"encoding/json"
	"net/http"
	"regexp"
	"strings"
)

type callIDKey struct{ model, path string }

// Chat 和 Messages 允许长调用 ID。只有后端明确转述了 Responses 的 ID 限制，才按相同规则重试。
var callIDError = regexp.MustCompile(`Invalid 'input\[\d+\]\.(?:call_)?id'`)

var idLengthError = regexp.MustCompile(`Expected a string with maximum length 64\b`)

func callIDRefusal(data []byte) bool {
	var fault struct {
		Error   struct{ Message string }
		Message string
	}
	if json.Unmarshal(data, &fault) != nil {
		return false
	}
	msg := beforeRequestEcho(fault.Error.Message)
	if msg == "" {
		msg = beforeRequestEcho(fault.Message)
	}
	at := callIDError.FindStringIndex(msg)
	if at == nil {
		return false
	}
	rest := msg[at[1]:]
	rest = rest[:min(len(rest), 1100)]
	return idLengthError.MatchString(rest) ||
		strings.Contains(rest, "Expected an ID that contains letters, numbers, underscores, or dashes")
}

func (s *Service) callIDSender(model, path string, list modelList, send generationSend) generationSend {
	key := callIDKey{model, path}
	_, learned := s.shortCallIDs.Load(key)
	bound := learned
	return func(body []byte) (*http.Response, error) {
		if bound {
			body, _ = fitMessageCallIDs(path, body)
		}
		res, err := send(body)
		if !bound && err == nil && (res.StatusCode == 400 || res.StatusCode == 422) && callIDRefusal(peekClientError(res)) {
			fitted, changed := fitMessageCallIDs(path, body)
			if !changed {
				return res, nil
			}
			_ = res.Body.Close()
			bound = true
			res, err = send(fitted)
		}
		if bound && !learned && err == nil && res.StatusCode/100 == 2 && list.endpoints(model) != nil {
			s.shortCallIDs.Store(key, struct{}{})
			learned = true
		}
		return res, err
	}
}

// 仅修改协议指定的调用和结果字段，保留消息及工具参数中的其他 ID。
func fitMessageCallIDs(path string, body []byte) ([]byte, bool) {
	var edits []textEdit
	fit := func(obj []byte, at int, name string) {
		id := lastJSONMember(obj, name)
		if sum, long := longCallIDDigest(id.value); long {
			start := at + id.valueAt
			edits = append(edits, textEdit{start, start + len(id.value), `"` + hex.EncodeToString(sum[:]) + `"`})
		}
	}
	messages := lastJSONMember(body, "messages")
	eachObjectAt(messages.value, func(m []byte, at int) bool {
		at += messages.valueAt
		switch path {
		case "/chat/completions":
			fit(m, at, "tool_call_id")
			calls := lastJSONMember(m, "tool_calls")
			eachObjectAt(calls.value, func(call []byte, i int) bool {
				fit(call, at+calls.valueAt+i, "id")
				return true
			})
		case "/v1/messages":
			blocks := lastJSONMember(m, "content")
			eachObjectAt(blocks.value, func(block []byte, i int) bool {
				var buf [16]byte
				switch string(decodeASCIIString(lastJSONMember(block, "type").value, buf[:])) {
				case "tool_use":
					fit(block, at+blocks.valueAt+i, "id")
				case "tool_result":
					fit(block, at+blocks.valueAt+i, "tool_use_id")
				}
				return true
			})
		}
		return true
	})
	return applyEdits(body, edits)
}
