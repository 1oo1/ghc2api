package copilot

import (
	"bytes"
	"strconv"
)

// Vertex 拒绝无法终止的本地引用环。图中只连必须展开的边，允许空数组、可选或可空的属性不连边。
// 只删除环中代价最小的一处约束，优先让属性可选，其次让数组可空，最后才去掉引用本身。
const (
	refOptional = iota
	refEmptyArray
	refMapEntry
	refLink
	refPass
)

type geminiRefEdge struct {
	to, remove *jsonNode
	cost       int
}

func geminiNullable(s *jsonNode) bool {
	if n := s.get("nullable"); n != nil {
		return n.kind == 't'
	}
	hasNull := func(s *jsonNode) bool {
		for _, typ := range s.get("type").elements() {
			if geminiString(typ) == "null" {
				return true
			}
		}
		return false
	}
	for _, key := range []string{"anyOf", "oneOf"} {
		for _, branch := range s.get(key).elements() {
			if hasNull(branch) {
				return true
			}
		}
	}
	return hasNull(s)
}

// 将对象的成员索引起来，同一份很大的 $defs 被许多引用指向时仍只遍历一次。
type refIndex struct {
	members    map[*jsonNode]map[string]*jsonNode
	targets    map[*jsonNode]bool
	duplicates map[*jsonNode][]*jsonNode
}

func (idx refIndex) resolve(root *jsonNode, ref string) *jsonNode {
	if ref == "#" {
		return root
	}
	if len(ref) < 2 || ref[:2] != "#/" {
		return nil
	}
	n := root
	for _, token := range localRefTokens(ref) {
		switch {
		case n.isObject():
			if idx.members[n] == nil {
				idx.members[n] = make(map[string]*jsonNode, len(n.keys))
				for i, key := range n.keys {
					idx.members[n][key.name] = n.kids[i]
				}
			}
			n = idx.members[n][token]
		case n.isArray():
			i, err := strconv.Atoi(token)
			if err != nil || i < 0 || i >= len(n.kids) || strconv.Itoa(i) != token {
				return nil
			}
			n = n.kids[i]
		default:
			return nil
		}
		idx.targets[n] = true
	}
	return n
}

func (idx refIndex) edges(root, s *jsonNode) []geminiRefEdge {
	var edges []geminiRefEdge
	add := func(to, remove *jsonNode, cost int) {
		if to.isObject() {
			edges = append(edges, geminiRefEdge{to, remove, cost})
		}
	}
	if ref := s.get("$ref"); ref != nil {
		add(idx.resolve(root, geminiString(ref)), ref, refLink)
	}
	if props, required := s.get("properties"), s.get("required"); props.isObject() && required.isArray() {
		names := make(map[string]*jsonNode, len(required.kids))
		for _, key := range required.kids {
			if key.kind == '"' {
				name := key.text()
				if first := names[name]; first != nil {
					idx.duplicates[first] = append(idx.duplicates[first], key)
				} else {
					names[name] = key
				}
			}
		}
		for i, k := range props.keys {
			if key := names[k.name]; key != nil && !geminiNullable(props.kids[i]) {
				add(props.kids[i], key, refOptional)
			}
		}
	}
	if minimum := s.get("minItems"); minimum != nil && minimum.kind == '0' {
		if n, err := strconv.ParseFloat(minimum.text(), 64); err == nil && n > 0 {
			for _, key := range []string{"items", "prefixItems"} {
				for i, item := range s.get(key).elements() {
					if float64(i) >= n {
						break
					}
					add(item, minimum, refEmptyArray)
				}
			}
		}
	}
	for i, k := range s.keys {
		v := s.kids[i]
		switch k.name {
		case "additionalProperties":
			add(v, v, refMapEntry)
		case "patternProperties":
			for _, child := range v.kids {
				add(child, child, refMapEntry)
			}
		case "allOf", "anyOf", "oneOf", "dependentSchemas":
			for _, child := range v.kids {
				add(child, nil, refPass)
			}
		case "not", "if", "then", "else", "contains", "propertyNames", "unevaluatedProperties", "unevaluatedItems", "additionalItems", "contentSchema":
			add(v, nil, refPass)
		}
	}
	return edges
}

// 共用每次请求的查找预算。重查只经过还在路径上的节点。超出预算时丢弃本 schema 的所有修改。
const geminiRefWork = 2_000_000

func geminiToolRefLoops(body []byte) []byte {
	if !bytes.Contains(body, []byte(`"$ref"`)) {
		return body
	}
	at, tools := geminiToolsArray(body)
	if tools == nil {
		return body
	}
	budget := geminiRefWork
	var edits []textEdit
	forEachToolSchema(parseJSONTree(tools), func(schema *jsonNode) {
		if fixed := breakGeminiLoops(schema, &budget); fixed != nil {
			edits = append(edits, textEdit{at + schema.at, at + schema.at + len(schema.raw), string(fixed)})
		}
	})
	out, _ := applyEdits(body, edits)
	return out
}

func breakGeminiLoops(root *jsonNode, budget *int) []byte {
	if *budget <= 0 || !bytes.Contains(root.raw, []byte(`"$ref"`)) {
		return nil
	}
	var nodes []*jsonNode
	index := refIndex{
		members:    make(map[*jsonNode]map[string]*jsonNode),
		targets:    make(map[*jsonNode]bool),
		duplicates: make(map[*jsonNode][]*jsonNode),
	}
	graph := make(map[*jsonNode][]geminiRefEdge)
	walkGeminiSchemas(root, func(s *jsonNode) {
		*budget -= 1 + len(s.keys)
		if ref := s.get("$ref"); ref != nil {
			*budget -= bytes.Count(ref.raw, []byte("/"))
		}
		if *budget < 0 {
			return
		}
		nodes = append(nodes, s)
		graph[s] = index.edges(root, s)
	})
	if *budget < 0 {
		return nil
	}
	// 不能删掉其他引用所指向的子树。环中仍可去掉 $ref 本身。
	for _, edges := range graph {
		for i, edge := range edges {
			if edge.cost == refMapEntry && index.targets[edge.remove] {
				edges[i].cost = refPass
				edges[i].remove = nil
			}
		}
	}
	drop := map[*jsonNode]bool{}
	done := map[*jsonNode]bool{}
	stack := map[*jsonNode]int{}
	var path []geminiRefEdge
	// 找到回边后，从它沿栈回溯，取代价最低、距离回边最近的可删除项。
	var find func(*jsonNode) *jsonNode
	find = func(s *jsonNode) *jsonNode {
		stack[s] = len(path)
		defer delete(stack, s)
		for _, edge := range graph[s] {
			*budget--
			if *budget < 0 {
				return nil
			}
			if drop[edge.remove] || done[edge.to] {
				continue
			}
			if at, cycle := stack[edge.to]; cycle {
				best := edge
				*budget -= len(path) - at
				for i := len(path) - 1; i >= at; i-- {
					if path[i].cost < best.cost {
						best = path[i]
					}
				}
				return best.remove
			}
			path = append(path, edge)
			cut := find(edge.to)
			path = path[:len(path)-1]
			if cut != nil || *budget < 0 {
				return cut
			}
		}
		done[s] = true
		return nil
	}
	for _, s := range nodes {
		for !done[s] {
			cut := find(s)
			if *budget < 0 {
				return nil
			}
			if cut == nil {
				break
			}
			drop[cut] = true
			for _, dup := range index.duplicates[cut] {
				drop[dup] = true
			}
		}
	}
	if len(drop) == 0 {
		return nil
	}
	for _, s := range nodes {
		for _, k := range []string{"required", "patternProperties"} {
			v := s.get(k)
			if v == nil || len(v.kids) == 0 {
				continue
			}
			all := true
			for _, entry := range v.kids {
				all = all && drop[entry]
			}
			if all {
				drop[v] = true
			}
		}
	}
	return appendKeptSchema(nil, root, drop)
}

// 仅重建有环的 schema，标量仍用原文字节。
func appendKeptSchema(dst []byte, s *jsonNode, drop map[*jsonNode]bool) []byte {
	if !s.isObject() && !s.isArray() {
		return append(dst, s.raw...)
	}
	dst = append(dst, s.kind)
	start := len(dst)
	for i, v := range s.kids {
		if drop[v] {
			continue
		}
		if len(dst) > start {
			dst = append(dst, ',')
		}
		if s.isObject() {
			dst = append(dst, s.keys[i].raw...)
			dst = append(dst, ':')
		}
		dst = appendKeptSchema(dst, v, drop)
	}
	return append(dst, s.raw[len(s.raw)-1])
}
