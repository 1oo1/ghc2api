package copilot

import (
	"bytes"
	"regexp"
	"strings"
)

// Antigravity CLI 的系统指令有时是唯一的会话来源。只在同一顶层字段内
// 跨文本块匹配，不从用户消息、工具结果或其他嵌套对象中提取。
func antigravitySessionID(fields *requestFields) string {
	for _, key := range []string{"systemInstruction", "system_instruction", "instructions", "system"} {
		raw := fields.top[key]
		if !bytes.Contains(raw, []byte("Conversation ID:")) && !bytes.Contains(raw, []byte(`\u`)) {
			continue
		}
		if fields.sessionID(bodySessionIDs) != "" {
			return ""
		}
		if firstByte(raw) == '{' {
			if parts := lastJSONMember(raw, "parts").value; firstByte(parts) == '[' {
				raw = parts
			} else {
				raw = lastJSONMember(raw, "text").value
				if firstByte(raw) != '"' {
					continue
				}
			}
		}
		var group antigravityInstructions
		if firstByte(raw) == '[' {
			eachArrayValueAt(raw, func(part []byte, _ int) bool {
				if firstByte(part) == '{' {
					part = lastJSONMember(part, "text").value
				}
				group.readText(part)
				return true
			})
		} else {
			group.readText(raw)
		}
		if group.matched != "" {
			return group.matched
		}
	}
	return ""
}

// 目录末尾必须是独立的 brain 路径段和标准 UUID。Conversation ID 需与该 UUID 相同。
var antigravityArtifact = regexp.MustCompile(`(?i)[/\\]brain[/\\]([0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12})$`)

type antigravityInstructions struct {
	line, appLine, idLine, artifactLine int
	conversation, artifact, matched     string
}

// 三行顺序不限，首尾相距最多 20 行。取最后一组有效值，避免优先使用前面的示例。
func (g *antigravityInstructions) readText(raw []byte) {
	if firstByte(raw) != '"' {
		return
	}
	// 数组中的短文本也占一行，但无需为每个无转义的普通片段解码、分配内存。
	raw = bytes.TrimRight(raw, " \t\r\n")
	if !bytes.ContainsAny(raw, ":\\") {
		if len(raw) > 2 {
			g.line++
		}
		return
	}
	for line := range strings.Lines(decodeKey(raw)) {
		g.line++
		key, value, ok := strings.Cut(strings.TrimSpace(line), ":")
		if !ok {
			continue
		}
		value = strings.TrimSpace(value)
		switch key {
		case "App Data Directory":
			g.appLine = g.line
			if value == "" {
				g.appLine = 0
			}
		case "Conversation ID":
			g.idLine, g.conversation = g.line, value
		case "Artifact Directory Path":
			g.artifactLine, g.artifact = g.line, ""
			if m := antigravityArtifact.FindStringSubmatch(strings.TrimRight(value, `/\`)); m != nil {
				g.artifact = m[1]
			}
		default:
			continue
		}
		if g.appLine != 0 && g.artifact != "" && g.line-min(g.appLine, g.idLine, g.artifactLine) <= 20 &&
			strings.EqualFold(g.conversation, g.artifact) {
			g.matched = strings.ToLower(g.artifact)
		}
	}
}
