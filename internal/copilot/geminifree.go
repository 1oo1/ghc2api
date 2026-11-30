package copilot

import (
	"bytes"
	"encoding/json"
)

type geminiFreeStep struct {
	property string
	items    bool
}

type geminiFreePath []geminiFreeStep
type geminiFreeTools map[string][]geminiFreePath

func geminiString(n *jsonNode) string {
	if n != nil && n.kind == '"' {
		return n.text()
	}
	return ""
}

// geminiFreePaths 只沿可确定的原始声明查找，避免 Shapes 展平联合或元组后误判。
func geminiFreePaths(n *jsonNode, path geminiFreePath, paths *[]geminiFreePath) {
	if !n.isObject() || len(path) > 32 || geminiDuplicateKeys(n) {
		return
	}
	for _, key := range []string{"$ref", "$dynamicRef", "$recursiveRef", "anyOf", "oneOf", "allOf", "not", "if", "then", "else", "prefixItems", "enum", "const", "nullable", "dependentSchemas", "dependencies", "patternProperties", "contains"} {
		if n.get(key) != nil {
			return
		}
	}
	typeNode := n.get("type")
	typ := geminiString(typeNode)
	props, items := n.get("properties"), n.get("items")
	if len(path) != 0 && typ == "object" && geminiFreeObject(n) {
		*paths = append(*paths, append(geminiFreePath(nil), path...))
		return
	}
	if props.isObject() && !geminiDuplicateKeys(props) && items == nil && (typeNode == nil || typ == "object") {
		for i, key := range props.keys {
			geminiFreePaths(props.kids[i], append(path, geminiFreeStep{property: key.name}), paths)
		}
	}
	if items.isObject() && props == nil && (typeNode == nil || typ == "array") {
		geminiFreePaths(items, append(path, geminiFreeStep{items: true}), paths)
	}
}

func geminiDuplicateKeys(n *jsonNode) bool {
	if !n.isObject() {
		return false
	}
	seen := make(map[string]bool, len(n.keys))
	for _, key := range n.keys {
		if seen[key.name] {
			return true
		}
		seen[key.name] = true
	}
	return false
}

func geminiFreeObject(n *jsonNode) bool {
	for i, key := range n.keys {
		v := n.kids[i]
		switch key.name {
		case "type", "title", "description":
			if v.kind != '"' {
				return false
			}
		case "properties":
			if !v.isObject() || len(v.kids) != 0 {
				return false
			}
		case "additionalProperties":
			if v.kind != 't' && !(v.isObject() && len(v.kids) == 0) {
				return false
			}
		default:
			return false
		}
	}
	return true
}

func geminiFreeRequest(original, fitted []byte) ([]byte, geminiFreeTools) {
	_, source := geminiToolsArray(original)
	if source == nil {
		return fitted, nil
	}
	pathsByName := make(geminiFreeTools)
	seen := make(map[string]bool)
	for _, tool := range parseJSONTree(source).kids {
		fn := tool.get("function")
		if geminiDuplicateKeys(tool) || geminiDuplicateKeys(fn) {
			return fitted, nil
		}
		name := geminiString(fn.get("name"))
		if name == "" || seen[name] {
			continue
		}
		seen[name] = true // 与 Fit 一致，非标准工具也可能占用这个名字。
		if geminiString(tool.get("type")) == "function" {
			var paths []geminiFreePath
			geminiFreePaths(fn.get("parameters"), nil, &paths)
			if len(paths) != 0 {
				pathsByName[name] = paths
			}
		}
	}
	if len(pathsByName) == 0 {
		return fitted, nil
	}

	at, tools := geminiToolsArray(fitted)
	if tools == nil {
		return fitted, nil
	}
	active := make(geminiFreeTools)
	var edits []textEdit
	for _, tool := range parseJSONTree(tools).kids {
		if geminiString(tool.get("type")) != "function" {
			continue
		}
		fn := tool.get("function")
		name := geminiString(fn.get("name"))
		for _, path := range pathsByName[name] {
			n := fn.get("parameters")
			for _, step := range path {
				if step.items {
					n = n.get("items")
				} else {
					n = n.get("properties").get(step.property)
				}
			}
			if !n.isObject() || geminiString(n.get("type")) != "object" {
				continue
			}
			description := "Provide the object as JSON text."
			if original := geminiString(n.get("description")); original != "" {
				description = original + "\n" + description
			}
			schema := map[string]json.RawMessage{"type": json.RawMessage(`"string"`), "description": geminiQuote(description)}
			if title := n.get("title"); title != nil {
				schema["title"] = title.raw
			}
			replacement, _ := marshalLiteral(schema)
			edits = append(edits, textEdit{at + n.at, at + n.at + len(n.raw), string(replacement)})
			active[name] = append(active[name], path)
		}
		delete(pathsByName, name)
	}
	if len(edits) == 0 {
		return fitted, nil
	}
	active.editMessages(fitted, "messages", true, &edits)
	size := len(fitted)
	for _, e := range edits {
		size += len(e.text) - (e.to - e.from)
	}
	if size > maxRequestBody {
		return fitted, nil
	}
	out, _ := applyEdits(fitted, edits)
	return out, active
}

func geminiQuote(s string) json.RawMessage {
	raw, _ := marshalLiteral(s)
	return raw
}

// geminiArgumentEdits 遍历指定参数位置。对象内容保持原文，避免改变数字和未适配字段。
func geminiArgumentEdits(raw []byte, at int, path geminiFreePath, replay bool, edits *[]textEdit) {
	if len(path) != 0 {
		step := path[0]
		if !step.items {
			child, offset := geminiMember(raw, step.property)
			if child != nil {
				geminiArgumentEdits(child, at+offset, path[1:], replay, edits)
			}
			return
		}
		for i := arrayBody(raw); i >= 0; {
			i = skipJSONSpace(raw, i)
			if i >= len(raw) || raw[i] == ']' {
				break
			}
			end := valueEnd(raw, i)
			geminiArgumentEdits(raw[i:end], at+i, path[1:], replay, edits)
			i = skipJSONSpace(raw, end)
			if raw[i] == ']' {
				break
			}
			i++
		}
		return
	}
	if replay && firstByte(raw) == '{' {
		*edits = append(*edits, textEdit{at, at + len(raw), string(geminiQuote(string(raw)))})
	}
	if !replay && firstByte(raw) == '"' {
		literal := raw[:jsonStringEnd(raw, 0)+1]
		object := []byte(decodeKey(literal))
		if firstByte(object) == '{' && json.Valid(object) {
			*edits = append(*edits, textEdit{at, at + len(literal), string(object)})
		}
	}
}

func geminiArguments(args string, paths []geminiFreePath, replay bool) (string, bool) {
	raw := []byte(args)
	if len(paths) == 0 || firstByte(raw) != '{' || !json.Valid(raw) {
		return args, false
	}
	var edits []textEdit
	for _, path := range paths {
		geminiArgumentEdits(raw, 0, path, replay, &edits)
	}
	if len(edits) == 0 {
		return args, false
	}
	out, _ := applyEdits(raw, edits)
	return string(out), true
}

func (tools geminiFreeTools) restoreJSON(body []byte) ([]byte, bool) {
	if !json.Valid(body) {
		return body, false
	}
	var edits []textEdit
	tools.editMessages(body, "choices", false, &edits)
	return applyEdits(body, edits)
}

// geminiMember 使用偏移量逐层定位，避免为大消息与无关字段建树；重复字段视为不明确。
func geminiMember(object []byte, name string) (raw []byte, at int) {
	matched := false
	eachJSONMember(object, func(key, value []byte, offset int) {
		if decodeKey(key) == name {
			if matched {
				raw = nil
			} else {
				raw, at, matched = bytes.TrimRight(value, " \t\r\n"), offset, true
			}
		}
	})
	return
}

func (tools geminiFreeTools) editMessages(body []byte, field string, replay bool, edits *[]textEdit) {
	list, listAt := geminiMember(body, field)
	eachObjectAt(list, func(msg []byte, at int) bool {
		at += listAt
		if replay {
			role, _ := geminiMember(msg, "role")
			if firstByte(role) != '"' || decodeKey(role) != "assistant" {
				return true
			}
		} else {
			var offset int
			msg, offset = geminiMember(msg, "message")
			at += offset
		}
		calls, callsAt := geminiMember(msg, "tool_calls")
		eachObjectAt(calls, func(call []byte, callAt int) bool {
			fn, fnAt := geminiMember(call, "function")
			name, _ := geminiMember(fn, "name")
			if firstByte(name) != '"' {
				return true
			}
			paths := tools[decodeKey(name)]
			args, argsAt := geminiMember(fn, "arguments")
			if firstByte(args) == '"' {
				if value, changed := geminiArguments(decodeKey(args), paths, replay); changed {
					start := at + callsAt + callAt + fnAt + argsAt
					*edits = append(*edits, textEdit{start, start + len(args), string(geminiQuote(value))})
				}
			}
			return true
		})
		return true
	})
}
