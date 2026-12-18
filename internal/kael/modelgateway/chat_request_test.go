package modelgateway

import (
	"encoding/json"
	"reflect"
	"testing"
)

func TestChatRequest(t *testing.T) {
	data, err := chatRequest([]byte(`{
		"model":"m","stream":true,"instructions":"rules","include":["reasoning.encrypted_content"],
		"tools":[{"type":"function","name":"inspect","parameters":{"type":"object"}}],
		"tool_choice":{"type":"function","name":"inspect"},
		"input":[
			{"role":"user","content":[{"type":"input_text","text":"look"},{"type":"input_image","image_url":"data:image/png;base64,AA=="}]},
			{"type":"message","role":"assistant","content":[{"type":"output_text","text":"checking"}]},
			{"type":"function_call","call_id":"a","name":"inspect","arguments":"{}"},
			{"type":"function_call","call_id":"b","name":"inspect","arguments":"{}"},
			{"type":"function_call_output","call_id":"b","output":"second"},
			{"type":"function_call_output","call_id":"a","output":[{"type":"input_text","text":"first"}]}
		]}`))
	if err != nil {
		t.Fatal(err)
	}
	var got, want any
	if err = json.Unmarshal(data, &got); err != nil {
		t.Fatal(err)
	}
	if err = json.Unmarshal([]byte(`{
		"model":"m","stream":true,"stream_options":{"include_usage":true},
		"tools":[{"type":"function","function":{"name":"inspect","parameters":{"type":"object"}}}],
		"tool_choice":{"type":"function","function":{"name":"inspect"}},
		"messages":[
			{"role":"system","content":"rules"},
			{"role":"user","content":[{"type":"text","text":"look"},{"type":"image_url","image_url":{"url":"data:image/png;base64,AA=="}}]},
			{"role":"assistant","content":"checking","tool_calls":[
				{"type":"function","id":"a","function":{"name":"inspect","arguments":"{}"}},
				{"type":"function","id":"b","function":{"name":"inspect","arguments":"{}"}}]},
			{"role":"tool","tool_call_id":"b","content":"second"},
			{"role":"tool","tool_call_id":"a","content":"first"}
		]}`), &want); err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("unexpected converted request: %s (%v)", data, err)
	}
}

func TestChatRequestRejectsMissingHistory(t *testing.T) {
	for _, body := range []string{
		`{"input":"continue","previous_response_id":"r"}`,
		`{"input":[{"type":"item_reference","id":"item"}]}`,
		`{"input":[{"role":"user","content":[{"type":"input_file","file_id":"f"}]}]}`,
	} {
		if _, err := chatRequest([]byte(body)); err == nil {
			t.Fatalf("accepted incomplete chat history %s", body)
		}
	}
}
