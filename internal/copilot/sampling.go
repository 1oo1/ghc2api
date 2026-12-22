package copilot

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"regexp"
	"strings"
)

// 部分模型在推理时拒绝采样参数。拒绝按账号、模型和推理状态记忆，三种协议共用。
type samplingKey struct {
	model, class string
}

type samplingFields uint8

const (
	temperatureField samplingFields = 1 << iota
	topPField
)

func samplingField(name string) samplingFields {
	switch name {
	case "temperature":
		return temperatureField
	case "top_p":
		return topPField
	}
	return 0
}

var reasoningModelName = regexp.MustCompile(`^(?:o[1-9]\d*(?:-|$)|gpt-(?:[5-9]|[1-9]\d+)(?:[.-]|$))`)

func samplingClass(path string, body []byte) string {
	type level struct {
		Effort string `json:"effort"`
	}
	var req struct {
		Effort    string `json:"reasoning_effort"`
		Reasoning *level `json:"reasoning"`
		Output    level  `json:"output_config"`
	}
	if json.Unmarshal(body, &req) != nil {
		return "default"
	}
	var effort string
	if req.Reasoning != nil {
		effort = req.Reasoning.Effort
	}
	switch path {
	case "/chat/completions":
		if req.Effort != "" {
			effort = req.Effort
		} else if effort == "" {
			effort = req.Output.Effort
		}
	case "/v1/messages":
		effort = req.Output.Effort
	case "/responses":
		if req.Reasoning != nil && bytes.Contains(body, []byte(`"configuration_update"`)) {
			eachObject(lastJSONMember(body, "input").value, func(item []byte) bool {
				if string(lastJSONMember(item, "type").value) == `"configuration_update"` {
					var update level
					if json.Unmarshal(lastJSONMember(item, "reasoning").value, &update) == nil && update.Effort != "" {
						effort = update.Effort
					}
				}
				return true
			})
		}
	}
	switch strings.ToLower(strings.TrimSpace(effort)) {
	case "none":
		return "none"
	case "":
		return "default"
	default:
		return "on"
	}
}

func (drop samplingFields) omit(body []byte) []byte {
	if drop == 0 {
		return body
	}
	// 只改顶层对象，嵌套字段与原始数字字面量逐字节保留。
	out := make([]byte, 1, len(body))
	out[0] = '{'
	eachJSONMember(body, func(key, value []byte, _ int) {
		if drop&samplingField(decodeKey(key)) != 0 {
			return
		}
		if len(out) > 1 {
			out = append(out, ',')
		}
		out = append(out, key...)
		out = append(out, ':')
		out = append(out, value...)
	})
	return append(out, '}')
}

type generationSend func([]byte) (*http.Response, error)

// samplingSender 包住每一次实际发送，使失效项清理、图片裁剪等重试也沿用同一份省略规则。
// 每次重试必须至少再去掉一个实际发出且被拒绝的参数，因此最多重试两次。
func (s *Service) samplingSender(model, path string, list modelList, body []byte, send generationSend) generationSend {
	if !bytes.Contains(body, []byte(`"temperature"`)) && !bytes.Contains(body, []byte(`"top_p"`)) && !bytes.Contains(body, []byte(`\u`)) {
		return send
	}
	var fields samplingFields
	eachJSONMember(body, func(key, _ []byte, _ int) { fields |= samplingField(decodeKey(key)) })
	if fields == 0 {
		return send
	}
	name := strings.ToLower(model)
	reasoning := reasoningModelName.MatchString(name) && !strings.Contains(name, "-chat")
	key := samplingKey{model, samplingClass(path, body)}
	s.samplingMu.Lock()
	drop := s.samplingRefused[key] & fields
	s.samplingMu.Unlock()
	if reasoning && path != "/v1/messages" && (key.class == "on" || key.class == "default" && !list.ReasoningNone[model]) {
		drop = fields
	}
	var pending samplingFields
	return func(payload []byte) (*http.Response, error) {
		for {
			res, err := send(drop.omit(payload))
			if err != nil {
				return res, err
			}
			if res.StatusCode/100 == 2 && pending != 0 && list.endpoints(model) != nil {
				// 只记住重试成功的组合。列表获取失败时，避免长期保存任意客户端模型名。
				s.samplingMu.Lock()
				if s.samplingRefused == nil {
					s.samplingRefused = make(map[samplingKey]samplingFields)
				}
				s.samplingRefused[key] |= pending
				s.samplingMu.Unlock()
				pending = 0
			}
			if drop == fields || (res.StatusCode != http.StatusBadRequest && res.StatusCode != http.StatusUnprocessableEntity) {
				return res, nil
			}
			refused := samplingRefusal(res) & (fields &^ drop)
			if refused == 0 {
				return res, nil
			}
			if reasoning {
				// 推理模型可能只报第一个参数，已知同时拒绝两项。
				refused = fields &^ drop
			}
			_ = res.Body.Close()
			drop |= refused
			pending |= refused
		}
	}
}

var (
	unsupportedSampling = regexp.MustCompile(`(?i)^(?:unsupported parameter:\s*|(?:parameter|field)\s+)?['"\x60]?(temperature|top_p)['"\x60]?\s+(?:is\s+)?(?:unsupported|not supported|deprecated)(?: (?:with|by|for|on) (?:this|the) model)?\.?(?: \(tid: [\w-]+\))?$`)
	namedSampling       = regexp.MustCompile(`(?i)^(?:unsupported (?:parameter|field|argument|property)|unknown (?:field|parameter|name)):\s*['"\x60]?(temperature|top_p)['"\x60]?\.?$`)
	defaultSampling     = regexp.MustCompile(`(?i)^(?:unsupported value:\s*)?['"\x60](temperature|top_p)['"\x60]\s+does not support\b.{0,120}?\bonly the default\b`)
)

// samplingRefusal 只看上游错误本身，不从回显的输入、嵌套工具字段或普通值域错误推断参数不受支持。
func samplingRefusal(res *http.Response) samplingFields {
	var data []byte
	if res.StatusCode == http.StatusBadRequest {
		data = peekErrorBody(res)
	} else {
		// 422 平时直接流式透传。检查后放回已读部分，过大的错误也不会截断。
		var err error
		data, err = io.ReadAll(io.LimitReader(res.Body, maxMetadataBody+1))
		res.Body = struct {
			io.Reader
			io.Closer
		}{io.MultiReader(bytes.NewReader(data), res.Body), res.Body}
		if err != nil || len(data) > maxMetadataBody {
			return 0
		}
	}
	type fault struct {
		Param, Code, Type, Message string
		Loc                        json.RawMessage
	}
	var wire struct {
		Error *fault
		fault
	}
	if json.Unmarshal(data, &wire) != nil {
		return 0
	}
	f := wire.fault
	if wire.Error != nil {
		f = *wire.Error
	}
	if len(f.Loc) != 0 || f.Code == "model_not_supported" {
		return 0
	}
	if f.Code == "unsupported_parameter" && f.Param != "" {
		return samplingField(f.Param)
	}
	msg := strings.TrimSpace(beforeRequestEcho(f.Message))
	match := defaultSampling.FindStringSubmatch(msg)
	if match == nil && f.Code != "unsupported_value" && f.Type != "unsupported_value" {
		match = unsupportedSampling.FindStringSubmatch(msg)
		if match == nil {
			match = namedSampling.FindStringSubmatch(msg)
		}
	}
	if match == nil {
		return 0
	}
	field := strings.ToLower(match[1])
	if f.Param != "" && f.Param != field {
		return 0
	}
	return samplingField(field)
}
