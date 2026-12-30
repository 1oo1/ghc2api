package copilot

import (
	"bytes"
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// 禁用字段按账号、模型、推理状态跨协议复用。固定值还要区分协议和显式思考开关。
type samplingKey struct {
	model, class, path string
}

type samplingRule struct {
	value    string // 为空时省略这个字段
	required bool   // 省略也被拒过，后续缺省时补值
}

type samplingRules map[string]samplingRule

var samplingNames = []string{"temperature", "top_p", "top_k", "presence_penalty", "frequency_penalty"}

var reasoningModelName = regexp.MustCompile(`^(?:o[1-9]\d*(?:-|$)|gpt-(?:[5-9]|[1-9]\d+)(?:[.-]|$))`)

// 只索引需要的顶层字段，忽略无关字段的类型错误和历史消息中的同名字段。
func samplingFields(body []byte) map[string][]byte {
	fields := map[string][]byte{}
	eachJSONMember(body, func(key, value []byte, _ int) {
		var buf [32]byte
		k := decodeASCIIString(key, buf[:])
		switch string(k) {
		case "thinking", "enable_thinking", "reasoning_effort", "reasoning", "output_config", "input":
		default:
			if !slices.Contains(samplingNames, string(k)) {
				return
			}
		}
		fields[string(k)] = bytes.TrimSpace(value)
	})
	return fields
}

func samplingClasses(path string, fields map[string][]byte) (class, thinking string) {
	level := func(v []byte) string {
		effort, _ := rawString(lastJSONMember(v, "effort").value)
		return effort
	}
	thinkType, _ := rawString(lastJSONMember(fields["thinking"], "type").value)
	effort := level(fields["reasoning"])
	switch path {
	case "/chat/completions":
		if v, _ := rawString(fields["reasoning_effort"]); v != "" {
			effort = v
		} else if effort == "" {
			effort = level(fields["output_config"])
		}
	case "/v1/messages":
		effort = level(fields["output_config"])
	case "/responses":
		if firstByte(fields["reasoning"]) == '{' && bytes.Contains(fields["input"], []byte("configuration_update")) {
			eachObject(fields["input"], func(item []byte) bool {
				if string(lastJSONMember(item, "type").value) == `"configuration_update"` {
					if v := level(lastJSONMember(item, "reasoning").value); v != "" {
						effort = v
					}
				}
				return true
			})
		}
	}

	class = "on"
	switch strings.ToLower(strings.TrimSpace(effort)) {
	case "none":
		class = "none"
	case "":
		class = "default"
		if path == "/v1/messages" {
			switch thinkType {
			case "":
			case "disabled", "between_tools":
				class = "none"
			default:
				class = "on"
			}
		}
	}
	thinking = class
	enable := string(fields["enable_thinking"])
	if thinkType != "" || enable == "true" || enable == "false" {
		thinking = "on"
		if thinkType == "disabled" || thinkType == "" && enable == "false" {
			thinking = "none"
		}
	}
	return class, thinking
}

// apply 只改顶层字段。缺省的固定值按字段表顺序补在末尾，嵌套内容和数字字面量保持不变。
func (rules samplingRules) apply(body []byte) []byte {
	if len(rules) == 0 {
		return body
	}
	out := make([]byte, 1, len(body)+128)
	out[0] = '{'
	add := func(key, value []byte) {
		if len(out) > 1 {
			out = append(out, ',')
		}
		out = append(out, key...)
		out = append(out, ':')
		out = append(out, value...)
	}
	seen := map[string]bool{}
	eachJSONMember(body, func(key, value []byte, _ int) {
		name := decodeKey(key)
		if rule, ok := rules[name]; ok {
			if rule.value == "" || seen[name] {
				return
			}
			seen[name] = true
			value = []byte(rule.value)
		}
		add(key, value)
	})
	for _, name := range samplingNames {
		if rule := rules[name]; rule.required && !seen[name] {
			add(quoteJSON(name), []byte(rule.value))
		}
	}
	return append(out, '}')
}

func sameSample(raw []byte, value string) bool {
	if len(raw) == 0 || value == "" {
		return false
	}
	got, err := strconv.ParseFloat(string(raw), 64)
	want, _ := strconv.ParseFloat(value, 64)
	return err == nil && got == want
}

func (s *Service) rememberSampling(drop, fixed samplingKey, changes samplingRules) {
	s.samplingMu.Lock()
	defer s.samplingMu.Unlock()
	if s.sampling == nil {
		s.sampling = make(map[samplingKey]samplingRules)
	}
	for name, rule := range changes {
		key := drop
		if rule.value != "" {
			key = fixed
		}
		if s.sampling[key] == nil {
			s.sampling[key] = samplingRules{}
		}
		s.sampling[key][name] = rule
	}
}

type generationSend func([]byte) (*http.Response, error)

// samplingSender 使图片裁剪、失效项清理等重试沿用同一规则。每个采样字段最多触发一次重试。
func (s *Service) samplingSender(model, path string, list modelList, body []byte, send generationSend) generationSend {
	fields := samplingFields(body)
	class, thinking := samplingClasses(path, fields)
	dropKey := samplingKey{model, class, ""}
	fixedKey := samplingKey{model, thinking, path}
	s.samplingMu.Lock()
	rules := samplingRules{}
	maps.Copy(rules, s.sampling[dropKey])
	known := maps.Clone(s.sampling[fixedKey])
	s.samplingMu.Unlock()
	name := strings.ToLower(model)
	reasoning := reasoningModelName.MatchString(name) && !strings.Contains(name, "-chat")
	if reasoning && path != "/v1/messages" && (class == "on" || class == "default" && !list.ReasoningNone[model]) {
		rules["temperature"], rules["top_p"] = samplingRule{}, samplingRule{}
	}
	for f := range rules {
		if len(fields[f]) == 0 {
			delete(rules, f)
		}
	}
	for f, rule := range known {
		at := fields[f]
		if rule.required || len(at) > 0 && firstByte(at) != 'n' {
			if sameSample(at, rule.value) {
				delete(rules, f)
			} else {
				rules[f] = rule
			}
		}
	}

	pending := samplingRules{}
	tried := map[string]bool{}
	return func(payload []byte) (*http.Response, error) {
		sent := rules.apply(payload)
		res, err := send(sent)
		for err == nil && (res.StatusCode == 400 || res.StatusCode == 422) {
			fault := readSamplingFault(peekClientError(res))
			field, value, deprecated := fault.refusal()
			restore := field == ""
			if restore {
				// 固定值被新的范围限制拒绝时，只恢复被我们替换过的字段。
				for _, f := range samplingNames {
					if known[f].value != "" && fault.names(f) {
						field = f
						break
					}
				}
			}
			if field == "" || tried[field] {
				break
			}
			tried[field] = true
			at := lastJSONMember(sent, field).value
			leftOut := len(at) == 0 || firstByte(at) == 'n'
			previous := known[field]
			if sameSample(at, previous.value) {
				// 只撤销实际用过的旧值，避免覆盖并发请求学到的不同规则。
				s.samplingMu.Lock()
				if s.sampling[fixedKey][field] == previous {
					delete(s.sampling[fixedKey], field)
				}
				s.samplingMu.Unlock()
				delete(known, field)
			}
			if restore {
				if rules[field].value == "" {
					break
				}
				delete(rules, field)
			} else if value != "" {
				if sameSample(at, value) {
					break
				}
				rule := samplingRule{value, previous.required || leftOut}
				rules[field], pending[field] = rule, rule
			} else {
				if len(at) == 0 {
					break
				}
				drop := []string{field}
				if deprecated {
					drop = samplingNames[:3]
				} else if reasoning {
					drop = append(drop, "temperature", "top_p")
				}
				for _, f := range drop {
					if len(lastJSONMember(sent, f).value) != 0 {
						tried[f] = true
						rules[f], pending[f] = samplingRule{}, samplingRule{}
					}
				}
			}
			sent = rules.apply(payload)
			again, sendErr := send(sent)
			if value != "" || restore {
				if sendErr != nil {
					return res, nil
				}
				// 给定值仍遭同一字段拒绝，保留最初的错误，避免循环改值。
				if (again.StatusCode == 400 || again.StatusCode == 422) && readSamplingFault(peekClientError(again)).names(field) {
					_ = again.Body.Close()
					return res, nil
				}
			}
			_ = res.Body.Close()
			res, err = again, sendErr
		}
		if err == nil && res.StatusCode/100 == 2 && len(pending) != 0 && list.endpoints(model) != nil {
			s.rememberSampling(dropKey, fixedKey, pending)
			clear(pending)
		}
		return res, err
	}
}

type inspectedError struct {
	io.ReadCloser
	data []byte
}

// 多个重试策略共用同一份正文。422 平时流式透传，过大也不能截断。
func peekClientError(res *http.Response) []byte {
	if seen, ok := res.Body.(*inspectedError); ok {
		return seen.data
	}
	var data []byte
	if res.StatusCode == http.StatusBadRequest {
		data = peekErrorBody(res)
	} else {
		var err error
		data, err = io.ReadAll(io.LimitReader(res.Body, maxMetadataBody+1))
		res.Body = struct {
			io.Reader
			io.Closer
		}{io.MultiReader(bytes.NewReader(data), res.Body), res.Body}
		if err != nil || len(data) > maxMetadataBody {
			data = nil
		}
	}
	res.Body = &inspectedError{res.Body, data}
	return data
}

const samplingPattern = `(temperature|top_p|top_k|presence_penalty|frequency_penalty)`

var (
	unsupportedSampling = regexp.MustCompile(`(?i)^(?:unsupported parameter:\s*|(?:parameter|field)\s+)?['"\x60]?` + samplingPattern + `['"\x60]?\s+(?:is\s+)?(?:unsupported|not supported|deprecated)(?: (?:with|by|for|on) (?:this|the) model)?\.?(?: \(tid: [\w-]+\))?$`)
	namedSampling       = regexp.MustCompile(`(?i)^(?:unsupported (?:parameter|field|argument|property)|unknown (?:field|parameter|name)):\s*['"\x60]?` + samplingPattern + `['"\x60]?\.?$`)
	defaultSampling     = regexp.MustCompile(`(?i)^(?:unsupported value:\s*)?['"\x60]` + samplingPattern + `['"\x60]\s+does not support\b.{0,120}?\bonly the default\b`)
	fixedSampling       = regexp.MustCompile(`(?i)^(?:[\w -]+:\s*)?(?:invalid\s+)?['"\x60]?(temperature|top_?p|top_?k|presence_?penalty|frequency_?penalty)['"\x60]?\s*:?\s+only (-?(?:0|[1-9]\d*)(?:\.\d+)?) is allowed(?: for this model)?\.?(?: request id: [\w-]+)?$`)
)

func validFixedSample(field, value string) bool {
	if len(value) > 12 {
		return false
	}
	n, err := strconv.ParseFloat(value, 64)
	if err != nil {
		return false
	}
	switch field {
	case "temperature":
		return n >= 0 && n <= 2
	case "top_p":
		return n > 0 && n <= 1
	case "top_k":
		return n >= 1 && n <= 1000 && n == float64(int(n))
	case "presence_penalty", "frequency_penalty":
		return n >= -2 && n <= 2
	}
	return false
}

type samplingFault struct {
	Param, Code, Type, Message string
	Loc                        json.RawMessage
}

// 只接受错误对象和已知网关的一层包装，不遍历回显或工具字段。
func readSamplingFault(data []byte) samplingFault {
	for depth := 0; depth < 2; depth++ {
		var wire struct {
			Error *samplingFault
			samplingFault
		}
		if json.Unmarshal(data, &wire) != nil {
			return samplingFault{}
		}
		f := wire.samplingFault
		if wire.Error != nil {
			f = *wire.Error
		}
		if len(f.Loc) != 0 || f.Code == "model_not_supported" {
			return samplingFault{}
		}
		f.Message = strings.TrimSpace(beforeRequestEcho(f.Message))
		if rest, wrapped := strings.CutPrefix(f.Message, "bad_response_status_code:"); wrapped {
			data = []byte(rest)
			continue
		}
		return f
	}
	return samplingFault{}
}

var samplingMention = regexp.MustCompile(`(?i)^(?:invalid (?:parameter:? )?)?['"\x60]?` + samplingPattern + `\b`)

func (f samplingFault) names(name string) bool {
	if f.Param != "" {
		return f.Param == name
	}
	if field, _, _ := f.refusal(); field != "" {
		return field == name
	}
	m := samplingMention.FindStringSubmatch(f.Message)
	return m != nil && strings.EqualFold(m[1], name)
}

func (f samplingFault) refusal() (field, value string, deprecated bool) {
	msg := f.Message
	if m := fixedSampling.FindStringSubmatch(msg); m != nil {
		for _, name := range samplingNames {
			if strings.EqualFold(strings.ReplaceAll(name, "_", ""), strings.ReplaceAll(m[1], "_", "")) &&
				(f.Param == "" || f.Param == name) && validFixedSample(name, m[2]) {
				return name, m[2], false
			}
		}
		return
	}
	if f.Code == "unsupported_parameter" && slices.Contains(samplingNames, f.Param) {
		field = f.Param
	} else {
		match := defaultSampling.FindStringSubmatch(msg)
		if match == nil && f.Code != "unsupported_value" && f.Type != "unsupported_value" {
			match = unsupportedSampling.FindStringSubmatch(msg)
			if match == nil {
				match = namedSampling.FindStringSubmatch(msg)
			}
		}
		if match == nil {
			return
		}
		field = strings.ToLower(match[1])
		if f.Param != "" && f.Param != field {
			return "", "", false
		}
	}
	return field, "", slices.Contains(samplingNames[:3], field) && strings.Contains(strings.ToLower(msg), "is deprecated for this model")
}
