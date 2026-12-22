package copilot

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"log/slog"
	"net/http"
	"regexp"
	"strconv"
)

const omittedHistoryImage = `{"type":"text","text":"[An earlier image was omitted to stay within the model's image limit.]"}`

const duplicateHistoryImage = `{"type":"text","text":"[A duplicate image was omitted.]"}`

var imageCapMessage = regexp.MustCompile(`(?i)^too many images: maximum allowed for model (\S+) is ([0-9]+)(?:, got [0-9]+)?\s*$`)

func (s *Service) imageCap(model string) int {
	s.imageCapsMu.Lock()
	defer s.imageCapsMu.Unlock()
	return s.imageCaps[model]
}

func (s *Service) learnImageCap(model string, limit int) int {
	s.imageCapsMu.Lock()
	defer s.imageCapsMu.Unlock()
	if old := s.imageCaps[model]; old > 0 && old < limit {
		return old
	}
	if s.imageCaps == nil {
		s.imageCaps = make(map[string]int)
	}
	s.imageCaps[model] = limit
	return limit
}

// learnRejectedImageCap 只根据上游明确拒绝学习上限；/models 中宣称的上限不一定实际执行。
func (s *Service) learnRejectedImageCap(res *http.Response, model string) int {
	if res.StatusCode != http.StatusBadRequest {
		return 0
	}
	var wire struct {
		Error struct{ Message string }
	}
	if json.Unmarshal(peekErrorBody(res), &wire) != nil {
		return 0
	}
	match := imageCapMessage.FindStringSubmatch(beforeRequestEcho(wire.Error.Message))
	if match == nil || match[1] != model {
		return 0
	}
	limit, err := strconv.Atoi(match[2])
	if err != nil || limit <= 0 {
		return 0
	}
	return s.learnImageCap(model, limit)
}

func (s *Service) retryGeminiImageCap(ctx context.Context, res *http.Response, originalBody, sentBody []byte, model string,
	send func([]byte) (*http.Response, error)) (*http.Response, error) {
	limit := s.learnRejectedImageCap(res, model)
	fitted, removed := fitGeminiImages(originalBody, limit)
	if removed == 0 || bytes.Equal(fitted, sentBody) {
		return res, nil
	}
	s.log(ctx, slog.LevelWarn, "上游拒绝图片超限，裁剪历史图片后重试", "model", model, "image_limit", limit, "omitted_images", removed)
	_ = res.Body.Close()
	retry, err := send(fitted)
	if err == nil {
		s.learnRejectedImageCap(retry, model)
	}
	return retry, err
}

// fitGeminiImages 只替换 Chat Completions 的 messages[*].content 中的图片部件，其余字节不变。
// 如果保留最后一条 user 消息仍无法满足上限，则不做任何修改。body 已由 handleGeneration 完整校验。
func fitGeminiImages(body []byte, limit int) ([]byte, int) {
	if limit <= 0 {
		return body, 0
	}
	messages := lastJSONMember(body, "messages")
	total, protected, latestUser := 0, 0, -1
	eachObjectAt(messages.value, func(message []byte, at int) bool {
		count := 0
		chatImageParts(message, func(_, _ int) bool { count++; return true })
		total += count
		role := lastJSONMember(message, "role").value
		var decoded [4]byte
		if firstByte(role) == '"' && string(decodeASCIIString(role, decoded[:])) == "user" {
			latestUser, protected = at, count
		}
		return true
	})
	if total <= limit || protected > limit {
		return body, 0
	}
	visitImages := func(visit func(start, end int, protected bool)) {
		eachObjectAt(messages.value, func(message []byte, at int) bool {
			offset := messages.valueAt + at
			chatImageParts(message, func(start, end int) bool {
				visit(offset+start, offset+end, at == latestUser)
				return true
			})
			return true
		})
	}
	// 代表位置为 0 表示最新 user 含该组；-1 表示历史组因超限被淘汰。
	groups := make(map[[sha256.Size]byte]int)
	historyGroups := 0
	visitImages(func(start, end int, isProtected bool) {
		key := sha256.Sum256(body[start:end])
		representative, exists := groups[key]
		if isProtected {
			if representative > 0 {
				historyGroups--
			}
			groups[key] = 0
		} else if !exists || representative > 0 {
			groups[key] = start
			if !exists {
				historyGroups++
			}
		}
	})
	toDrop := historyGroups + protected - limit
	if toDrop > 0 {
		visitImages(func(start, end int, isProtected bool) {
			if isProtected || toDrop == 0 {
				return
			}
			key := sha256.Sum256(body[start:end])
			if groups[key] == start {
				groups[key] = -1
				toDrop--
			}
		})
	}
	visitOmitted := func(visit func(start, end int, replacement string)) {
		visitImages(func(start, end int, isProtected bool) {
			if isProtected {
				return
			}
			switch representative := groups[sha256.Sum256(body[start:end])]; {
			case representative == -1:
				visit(start, end, omittedHistoryImage)
			case representative != start:
				visit(start, end, duplicateHistoryImage)
			}
		})
	}
	size, removed := len(body), 0
	visitOmitted(func(start, end int, replacement string) {
		size += len(replacement) - (end - start)
		removed++
	})
	if size > maxRequestBody {
		return body, 0
	}
	out, last := make([]byte, 0, size), 0
	visitOmitted(func(start, end int, replacement string) {
		out = append(out, body[last:start]...)
		out = append(out, replacement...)
		last = end
	})
	return append(out, body[last:]...), removed
}

func chatImageParts(message []byte, visit func(start, end int) bool) {
	content := lastJSONMember(message, "content")
	eachObjectAt(content.value, func(part []byte, at int) bool {
		kind := lastJSONMember(part, "type").value
		if firstByte(kind) == '"' {
			var decoded [11]byte
			switch string(decodeASCIIString(kind, decoded[:])) {
			case "image_url", "input_image":
				return visit(content.valueAt+at, content.valueAt+at+len(part))
			}
		}
		return true
	})
}

// lastJSONMember 定位短 ASCII 键最后一次出现的值，保留其在原文中的位置。
func lastJSONMember(object []byte, name string) (last jsonMember) {
	var decoded [16]byte
	eachJSONMember(object, func(key, value []byte, at int) {
		if string(decodeASCIIString(key, decoded[:])) == name {
			last.value, last.valueAt = bytes.TrimRight(value, " \t\r\n"), at
		}
	})
	return last
}
