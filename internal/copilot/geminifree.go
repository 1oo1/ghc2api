package copilot

import (
	"bytes"
	"encoding/json"
	"strings"
)

// 按原始 schema 保存需要转换的路径。扫描工具实参时按输入顺序一次写出，
// 不为数组的每个值记录编辑。叶子只区分自由对象和无约束的 JSON 值。
type geminiFreePath struct {
	properties map[string]*geminiFreePath
	items      *geminiFreePath
	anyValue   bool
}

type geminiFreeTools map[string]*geminiFreePath

func geminiString(n *jsonNode) string {
	if n != nil && n.kind == '"' {
		return n.text()
	}
	return ""
}

// geminiFreePaths 只沿可确定的原始声明查找，避免 Shapes 展平联合或元组后误判。
func geminiFreePaths(n *jsonNode, depth int, visit func(*jsonNode, bool)) *geminiFreePath {
	if !n.isObject() || depth > 32 || geminiDuplicateKeys(n) {
		return nil
	}
	for _, key := range []string{"$ref", "$dynamicRef", "$recursiveRef", "anyOf", "oneOf", "allOf", "not", "if", "then", "else", "prefixItems", "enum", "const", "dependentSchemas", "dependencies", "patternProperties", "contains"} {
		if n.get(key) != nil {
			return nil
		}
	}
	types := n.get("type")
	typ := geminiString(types)
	if types.isArray() {
		typ, _ = geminiTypeChoice(n, types)
	}
	anyValue := geminiFreeValue(n)
	if depth != 0 && (anyValue || typ == "object" && geminiFreeObject(n)) {
		visit(n, anyValue)
		return &geminiFreePath{anyValue: anyValue}
	}
	props, items := n.get("properties"), n.get("items")
	if props.isObject() && !geminiDuplicateKeys(props) && items == nil && (types == nil || typ == "object") {
		var children map[string]*geminiFreePath
		for i, k := range props.keys {
			if child := geminiFreePaths(props.kids[i], depth+1, visit); child != nil {
				if children == nil {
					children = make(map[string]*geminiFreePath)
				}
				children[k.name] = child
			}
		}
		if len(children) > 0 {
			return &geminiFreePath{properties: children}
		}
	}
	if items.isObject() && props == nil && (types == nil || typ == "array") {
		if child := geminiFreePaths(items, depth+1, visit); child != nil {
			return &geminiFreePath{items: child}
		}
	}
	return nil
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

// 空 schema 与只有注解的 schema 不限制值的类型。default 等会参与类型推断，不能当作注解。
func geminiFreeValue(n *jsonNode) bool {
	for _, k := range n.keys {
		switch k.name {
		case "$schema", "title", "description", "$comment", "examples", "deprecated", "readOnly", "writeOnly":
		default:
			return false
		}
	}
	return true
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

// geminiFreeRequest 只在原始声明上改写。后续 Fit 保留首个同名工具，Shapes 补出的空节点不参与参数转换。
func geminiFreeRequest(body []byte) ([]byte, geminiFreeTools) {
	at, tools := geminiToolsArray(body)
	if tools == nil {
		return body, nil
	}
	active := make(geminiFreeTools)
	seen := make(map[string]bool)
	var edits []textEdit
	for _, tool := range parseJSONTree(tools).kids {
		fn := tool.get("function")
		if geminiDuplicateKeys(tool) || geminiDuplicateKeys(fn) {
			return body, nil
		}
		name := geminiString(fn.get("name"))
		if name == "" || seen[name] {
			continue
		}
		seen[name] = true
		if geminiString(tool.get("type")) != "function" {
			continue
		}
		paths := geminiFreePaths(fn.get("parameters"), 0, func(n *jsonNode, anyValue bool) {
			description := "Provide the object as JSON text."
			if anyValue {
				description = "A JSON value, written as JSON text. Include the quotes of a JSON string."
			}
			if original := geminiString(n.get("description")); original != "" {
				description = original + "\n" + description
			}
			schema := map[string]json.RawMessage{"type": json.RawMessage(`"string"`), "description": geminiQuote(description)}
			if title := n.get("title"); title != nil {
				schema["title"] = title.raw
			}
			replacement, _ := marshalLiteral(schema)
			edits = append(edits, textEdit{at + n.at, at + n.at + len(n.raw), string(replacement)})
		})
		if paths != nil {
			active[name] = paths
		}
	}
	if len(edits) == 0 {
		return body, nil
	}
	active.editMessages(body, "messages", true, &edits)
	size := len(body)
	for _, e := range edits {
		size += len(e.text) - (e.to - e.from)
	}
	if size > maxRequestBody {
		return body, nil
	}
	out, _ := applyEdits(body, edits)
	return out, active
}

func geminiQuote(s string) json.RawMessage {
	raw, _ := marshalLiteral(s)
	return raw
}

// geminiArguments 按原文位置复制不变的片段。即使有数百万个数组元素，额外空间也只随输出大小增长。
func geminiArguments(args string, paths *geminiFreePath, replay bool) (string, bool) {
	if paths == nil {
		return args, false
	}
	raw := []byte(args)
	if firstByte(raw) != '{' || !json.Valid(raw) {
		return args, false
	}
	var out strings.Builder
	last := 0
	var walk func([]byte, int, *geminiFreePath)
	walk = func(value []byte, at int, path *geminiFreePath) {
		switch {
		case path.properties != nil:
			// 只记录声明中需要转换的键，重复键不改写。
			seen := make(map[string]int)
			eachJSONMember(value, func(key, _ []byte, _ int) {
				if name := decodeKey(key); path.properties[name] != nil {
					seen[name]++
				}
			})
			eachJSONMember(value, func(key, child []byte, offset int) {
				name := decodeKey(key)
				if seen[name] == 1 {
					walk(child, at+offset, path.properties[name])
				}
			})
			return
		case path.items != nil:
			for i := arrayBody(value); i >= 0; {
				i = skipJSONSpace(value, i)
				if i >= len(value) || value[i] == ']' {
					break
				}
				end := valueEnd(value, i)
				walk(value[i:end], at+i, path.items)
				i = skipJSONSpace(value, end)
				if i >= len(value) || value[i] == ']' {
					break
				}
				i++
			}
			return
		}
		value = bytes.TrimRight(value, " \t\r\n")
		if replay {
			if !path.anyValue && value[0] != '{' {
				return
			}
			out.WriteString(args[last:at])
			switch value[0] {
			case '{', '[', '"':
				out.Write(geminiQuote(string(value)))
			default:
				// JSON 数字、布尔值和 null 不含需要转义的字节。
				out.WriteByte('"')
				out.Write(value)
				out.WriteByte('"')
			}
		} else {
			if value[0] != '"' {
				return
			}
			literal := value[1 : len(value)-1]
			if bytes.IndexByte(literal, '\\') >= 0 {
				literal = []byte(decodeKey(value))
			}
			if (!path.anyValue && firstByte(literal) != '{') || !json.Valid(literal) {
				return
			}
			out.WriteString(args[last:at])
			out.Write(literal)
		}
		last = at + len(value)
	}
	walk(raw, 0, paths)
	if last == 0 {
		return args, false
	}
	out.WriteString(args[last:])
	return out.String(), true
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
