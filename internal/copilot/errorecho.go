package copilot

import (
	"bytes"
	"encoding/json"
	"regexp"
	"strings"
)

const echoLabel = `(?i)(?:^|[^a-z0-9])(request[ _]?(?:body|payload))`

var (
	echoInMessage = regexp.MustCompile(echoLabel + `"?\s*[:=]\s*[\[{]`)
	echoField     = regexp.MustCompile(echoLabel + `$`)
)

// 上游有时把请求原文附在错误信息后。只对错误判定去掉回显，不改回复和退避缓存。
// 要求标记后有分隔符和对象或数组，避免截断 "invalid request body" 等真正的报错。
func beforeRequestEcho(message string) string {
	if at := echoInMessage.FindStringSubmatchIndex(message); at != nil {
		return strings.TrimRight(message[:at[2]], " \t\r\n;|(")
	}
	return message
}

// 失效项错误可出现在纯文本或 JSON 的不同字段。跳过单独的请求字段，保留其后的错误信息。
func errorTextWithoutEcho(body []byte) string {
	if !bytes.ContainsAny(body, "qQ\\") {
		return string(body)
	}
	if !json.Valid(body) {
		return beforeRequestEcho(string(body))
	}
	var edits []textEdit
	for i := 0; i < len(body); {
		if body[i] != '"' {
			i++
			continue
		}
		start := i
		i = jsonStringEnd(body, i) + 1
		raw := body[start:i]
		if !bytes.ContainsAny(raw, "qQ\\") {
			continue
		}
		text, _ := stringValue(raw)
		if next := skipJSONSpace(body, i); next < len(body) && body[next] == ':' {
			value := skipJSONSpace(body, next+1)
			if (body[value] == '{' || body[value] == '[') && echoField.MatchString(text) {
				i = valueEnd(body, value)
				edits = append(edits, textEdit{value, i, "null"})
			}
		} else if prefix := beforeRequestEcho(text); len(prefix) != len(text) {
			edits = append(edits, textEdit{start, i, string(quoteJSON(prefix))})
		}
	}
	clean, _ := applyEdits(body, edits)
	return string(clean)
}
