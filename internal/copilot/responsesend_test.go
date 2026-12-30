package copilot

import (
	"fmt"
	"strings"
	"testing"
)

func responsesFrames(t *testing.T, s string) []map[string]any {
	t.Helper()
	events, tail := splitSSE(s)
	if tail != "" {
		t.Fatalf("不完整的尾部 %q", tail)
	}
	var got []map[string]any
	for _, ev := range events {
		data, _ := sseData(ev)
		m := decodeNumberJSON(t, data)
		if strings.HasPrefix(ev, "event:") && !strings.HasPrefix(ev, "event: "+m["type"].(string)+"\r\n") {
			t.Fatalf("错误的事件名或行尾 %q", ev)
		}
		got = append(got, m)
	}
	return got
}

func TestResponsesEndOpenItems(t *testing.T) {
	events := rotatingEvents()
	var missing []itemIDEvent
	for _, e := range events {
		if !strings.HasSuffix(e.typ, ".done") || !strings.Contains(e.data, `"output_index":3`) {
			missing = append(missing, e)
		}
	}
	missing[len(missing)-1].data = strings.Replace(missing[len(missing)-1].data, `"sequence_number":20`, `"sequence_number":18`, 1)
	in := buildSSE(missing, "\r\n")
	for _, step := range []int{1, 19, len(in)} {
		got, tail := runTidy(t, in, step)
		ev := responsesFrames(t, got+tail)
		if len(ev) != 21 || ev[18]["type"] != "response.function_call_arguments.done" || ev[18]["item_id"] != "fc_A3" || ev[18]["arguments"] != `{"city":"Paris"}` || ev[19]["type"] != "response.output_item.done" || ev[19]["item"].(map[string]any)["id"] != "fc_A3" {
			t.Fatal(got)
		}
		for i, e := range ev {
			if fmt.Sprint(e["sequence_number"]) != fmt.Sprint(i) {
				t.Fatal(e)
			}
		}
	}
}

func TestResponsesEndFromDeltas(t *testing.T) {
	const in = "data: " + `{"type":"response.output_item.added","item":{"id":"msg","type":"message","role":"assistant","status":"in_progress"}}` + "\n\n" +
		"data: " + `{"type":"response.content_part.added","item_id":"msg","content_index":2,"part":{"type":"refusal","refusal":""}}` + "\n\n" +
		"data: " + `{"type":"response.refusal.delta","item_id":"msg","content_index":2,"delta":"no"}` + "\n\n" +
		"data: " + `{"type":"response.output_item.added","output_index":4,"item":{"type":"function_call","id":"f","name":"run","call_id":"a"}}` + "\n\n" +
		"data: " + `{"type":"response.function_call_arguments.delta","output_index":4,"delta":"{\"n\":"}` + "\n\n" +
		"data: " + `{"type":"response.function_call_arguments.delta","output_index":4,"delta":"1.50}"}` + "\n\n" +
		"data: " + `{"type":"response.output_item.added","output_index":5,"item":{"type":"custom_tool_call","id":"c","call_id":"b","name":"edit"}}` + "\n\n" +
		"data: " + `{"type":"response.custom_tool_call_input.done","output_index":5,"input":"<x>"}` + "\n\n" +
		"data: " + `{"type":"response.completed","response":{"status":"completed"}}` + "\n\n"
	s := itemIDUpstream(t, "/responses", "text/event-stream", in)
	w := testRequest(s, "POST", "/responses", `{"model":"gpt-4.1","stream":true}`)
	got := w.Body.String()
	ev := responsesFrames(t, got)
	if len(ev) != 15 || ev[8]["type"] != "response.refusal.done" || ev[8]["refusal"] != "no" || ev[9]["type"] != "response.content_part.done" || ev[10]["item"].(map[string]any)["status"] != "completed" || ev[11]["arguments"] != `{"n":1.50}` || ev[13]["item"].(map[string]any)["input"] != "<x>" || strings.Contains(got, "event:") {
		t.Fatal(got)
	}
}

func TestResponsesOnlyListed(t *testing.T) {
	const in = "data: " + `{"type":"response.completed","response":{"output":[{"type":"message","role":"assistant","id":"msg","content":[{"type":"output_text","text":"yes","annotations":[]} ]},{"type":"function_call","id":"f","call_id":"fc","name":"run","arguments":"{}"},{"type":"function_call","id":"other","call_id":"fc","name":"run","arguments":"{}"},{"type":"custom_tool_call","call_id":"c","name":"edit","input":"x","status":"completed"}]}}` + "\n\n"
	got, _ := runTidy(t, in, 1)
	ev := responsesFrames(t, got)
	if len(ev) != 15 || ev[2]["delta"] != "yes" || ev[5]["type"] != "response.output_item.done" || ev[7]["delta"] != "{}" || ev[11]["delta"] != "x" || ev[12]["type"] != "response.custom_tool_call_input.done" || !strings.HasSuffix(got, in) {
		t.Fatal(got)
	}
	const had = "data: " + `{"type":"response.function_call_arguments.delta","output_index":4,"delta":"{}"}` + "\n\n"
	got, _ = runTidy(t, had+in, 7)
	if strings.Contains(got, "arguments.done") || strings.Contains(got, "input.done") || !strings.Contains(got, "output_text.done") {
		t.Fatal(got)
	}
}

func TestResponsesNoFalseEnds(t *testing.T) {
	const added = "data: " + `{"type":"response.output_item.added","output_index":0,"item":{"type":"function_call","id":"f","call_id":"c","name":"run"}}` + "\n\n"
	const delta = "data: " + `{"type":"response.function_call_arguments.delta","output_index":0,"delta":"{}"}` + "\n\n"
	const end = "data: " + `{"type":"response.completed","response":{"status":"completed"}}` + "\n\n"
	for _, in := range []string{
		added + delta, added + delta + strings.TrimSpace(end), added + added + delta + end,
		added + strings.Replace(delta, "{}", "{", 1) + end, added + strings.Replace(delta, "{}", "[]", 1) + end,
		strings.ReplaceAll(added+delta, "function_call", "custom_tool_call") + end,
		added + delta + strings.Replace(end, "response.completed", "response.failed", 1),
		added + delta + strings.Replace(end, `"completed"`, `"incomplete"`, 1),
		added + delta + strings.Replace(end, `"status"`, `"error":{},"status"`, 1),
		added + delta + strings.Replace(end, `"status"`, `"incomplete_details":{},"status"`, 1),
		"data: " + `{"type":"response.completed","response":{"output":[{"type":"custom_tool_call","call_id":"a","name":"x","input":"partial"},{"type":"function_call","call_id":"b","name":"x","arguments":"{"}]}}` + "\n\n",
	} {
		got, tail := runTidy(t, in, 3)
		if got+tail != in {
			t.Errorf("不应补全 %s", got+tail)
		}
	}
}

func TestResponsesMovedSequenceMultiline(t *testing.T) {
	const raw = "data: " + `{"type":"response.completed","sequence_number":0,` + "\ndata: " + `"response":{"output":[{"type":"function_call","name":"run","call_id":"c","arguments":"{}"}]}}` + "\n\n"
	got, _ := runTidy(t, raw, 3)
	ev := responsesFrames(t, got)
	if len(ev) != 5 || fmt.Sprint(ev[4]["sequence_number"]) != "4" || ev[4]["response"] == nil {
		t.Fatal(got)
	}
}

func TestResponsesBoundedTail(t *testing.T) {
	const input = "data: " + `{"type":"response.completed","response":{"output":[{"type":"function_call","name":"run","call_id":"c","arguments":"{}"}]}}` + "\n\n"
	var tidy itemIDTidy
	got := string(tidy.writeLimit([]byte(input[:40]), 50))
	got += string(tidy.writeLimit([]byte(input[40:]), 50))
	got += string(tidy.write([]byte(input))) + string(tidy.flush())
	if got != input+input || len(tidy.buf) != 0 {
		t.Fatal(got)
	}
}

func TestResponsesListedCustomTool(t *testing.T) {
	const input = "data: " + `{"type":"response.completed","response":{"output":[{"id":"fc_x","type":"function_call","name":"codemode","call_id":"call","arguments":"{\"input\":\"a\\nb\"}"}]}}` + "\n\n"
	s := itemIDUpstream(t, "/responses", "text/event-stream", input)
	w := testRequest(s, "POST", "/responses", syncCustomRequest)
	ev := responsesFrames(t, w.Body.String())
	if len(ev) != 5 || ev[0]["item"].(map[string]any)["type"] != "custom_tool_call" || ev[1]["delta"] != "a\nb" || ev[2]["item_id"] != "ctc_x" || ev[3]["item"].(map[string]any)["input"] != "a\nb" {
		t.Fatal(w.Body.String())
	}
}

func TestResponsesAmbiguousCallID(t *testing.T) {
	const added = "data: " + `{"type":"response.output_item.added","output_index":%d,"item":{"type":"function_call","id":"f%d","name":"run","call_id":"c"}}` + "\n\n"
	const completed = "data: " + `{"type":"response.completed","response":{"output":[{"type":"function_call","id":"f0","name":"run","call_id":"c","arguments":"{}"}]}}` + "\n\n"
	in := fmt.Sprintf(added, 0, 0) + fmt.Sprintf(added, 1, 1) + completed
	got, tail := runTidy(t, in, 1)
	if got+tail != in {
		t.Fatalf("同一 call_id 指向多项，不应替客户端执行两次 %s", got+tail)
	}
}

func TestResponsesToolTrackingBound(t *testing.T) {
	r := newResponseToolRestorer(grokCalls{"x": {Name: "x", Custom: true}})
	for i := range maxResponseItems + 2 {
		r.track(int64(i), fmt.Sprint(i), r.calls["x"], true)
	}
	if len(r.byID) > maxResponseItems || len(r.byIndex) > maxResponseItems {
		t.Fatal(len(r.byID), len(r.byIndex))
	}
	r.track(0, "0", grokCall{}, false)
	r.track(1, "1", grokCall{}, false)
	r.track(1, strings.Repeat("x", 1<<20), r.calls["x"], true)
	if r.byIndex[1] != nil {
		t.Fatal("不应永久保留超长调用 ID")
	}
}
