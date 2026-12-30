package copilot

import (
	"crypto/sha256"
	"encoding/json"
)

// schemaWork 按估算的字节数限制引用展开和合并。即便最终没写入结果，已做的工作仍然计入。
type schemaWork int64

func (w *schemaWork) take(n int) bool {
	if *w < 0 {
		return false
	}
	*w -= schemaWork(n)
	return *w >= 0
}

// schemaValues 按 JSON 编码去重。对象键顺序不影响结果，字符串、数字和数字原文仍能区分。
// 只存摘要，合并时按首次出现的顺序输出原值。
type schemaValues map[[sha256.Size]byte]bool

func (seen schemaValues) add(w *schemaWork, v any) bool {
	if !w.take(64) {
		return false
	}
	data, err := json.Marshal(v)
	if err != nil || !w.take(len(data)) {
		return false
	}
	sum := sha256.Sum256(data)
	if seen[sum] {
		return false
	}
	seen[sum] = true
	return true
}
