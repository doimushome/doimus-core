//go:build !needle_cgo

package ai

import "testing"

type scriptedClient struct{ response Response }

func (s scriptedClient) Complete(string, []ToolDef, string) (*Response, error) {
	return &s.response, nil
}

func (s scriptedClient) Close() {}

func scriptedEngine(response Response) *Engine {
	engine := New(Config{}, nil)
	engine.SetClient(scriptedClient{response: response})
	return engine
}

func lampDevices() []*DeviceEntry {
	return []*DeviceEntry{
		{ID: "lamp", Name: "Living room lamp", Type: "light", Capabilities: []string{"on", "brightness"}, State: map[string]interface{}{"on": false}},
	}
}

func TestExecuteAppliesCallInsideCalibratedRange(t *testing.T) {
	engine := scriptedEngine(Response{
		Success: true,
		FunctionCalls: []FunctionCall{{
			Name:      "set_power",
			Arguments: map[string]interface{}{"device": "lamp", "action": "on"},
		}},
		Confidence: 0.2,
	})

	result := engine.Execute("turn on the lamp", lampDevices())
	if !result.Applied || len(result.Actions) != 1 {
		t.Fatalf("expected the low-scoring but explicit call to apply, got %+v", result)
	}
	if result.Actions[0].State["on"] != true {
		t.Fatalf("state = %#v, want on=true", result.Actions[0].State)
	}
}

func TestExecuteConfidenceFloorBoundary(t *testing.T) {
	call := FunctionCall{
		Name:      "set_power",
		Arguments: map[string]interface{}{"device": "lamp", "action": "on"},
	}

	below := scriptedEngine(Response{Success: true, FunctionCalls: []FunctionCall{call}, Confidence: 0.14})
	if result := below.Execute("turn on the lamp", lampDevices()); !result.Pending || result.Applied {
		t.Fatalf("0.14 must stay pending, got %+v", result)
	}

	atFloor := scriptedEngine(Response{Success: true, FunctionCalls: []FunctionCall{call}, Confidence: MinExecuteConfidence})
	if result := atFloor.Execute("turn on the lamp", lampDevices()); !result.Applied || result.Pending {
		t.Fatalf("the floor itself must execute, got %+v", result)
	}
}

func TestExecuteKeepsSuppressedCallsInert(t *testing.T) {
	engine := scriptedEngine(Response{
		Success: true,
		SuppressedCalls: []FunctionCall{{
			Name:      "set_power",
			Arguments: map[string]interface{}{"device": "lamp", "action": "on"},
		}},
		Confidence: 0.1,
	})

	result := engine.Execute("turn on the lamp", lampDevices())
	if result.Applied || len(result.Actions) != 0 || result.Pending {
		t.Fatalf("suppressed call must not act or pend, got %+v", result)
	}
}

func TestExecuteRefusesWritesOnStateQuestion(t *testing.T) {
	engine := scriptedEngine(Response{
		Success: true,
		FunctionCalls: []FunctionCall{{
			Name:      "set_power",
			Arguments: map[string]interface{}{"device": "lamp", "action": "on"},
		}},
		Confidence: 0.3,
	})

	result := engine.Execute("is the lamp on", lampDevices())
	if result.Applied || len(result.Actions) != 0 {
		t.Fatalf("a state question must not write, got %+v", result)
	}
	if len(result.Refused) == 0 {
		t.Fatal("expected a refusal explaining that the turn was a question")
	}
}

func TestExecuteAllowsActionRequestStartingWithCanYou(t *testing.T) {
	engine := scriptedEngine(Response{
		Success: true,
		FunctionCalls: []FunctionCall{{
			Name:      "set_power",
			Arguments: map[string]interface{}{"device": "lamp", "action": "on"},
		}},
		Confidence: 0.3,
	})

	result := engine.Execute("can you turn on the lamp", lampDevices())
	if !result.Applied || len(result.Actions) != 1 {
		t.Fatalf("an action request must still apply, got %+v", result)
	}
}

func TestExecuteRefusesMalformedPowerAction(t *testing.T) {
	engine := scriptedEngine(Response{
		Success: true,
		FunctionCalls: []FunctionCall{{
			Name:      "set_power",
			Arguments: map[string]interface{}{"device": "lamp", "action": "toggle"},
		}},
		Confidence: 0.3,
	})

	result := engine.Execute("turn on the lamp", lampDevices())
	if result.Applied || len(result.Actions) != 0 {
		t.Fatalf("an unparsable action must not become an off write, got %+v", result)
	}
}

func TestExecuteRefusesUnknownTool(t *testing.T) {
	engine := scriptedEngine(Response{
		Success: true,
		FunctionCalls: []FunctionCall{{
			Name:      "reboot_device",
			Arguments: map[string]interface{}{"device": "lamp", "on": true},
		}},
		Confidence: 0.3,
	})

	result := engine.Execute("reboot the lamp", lampDevices())
	if result.Applied || len(result.Actions) != 0 {
		t.Fatalf("an undeclared tool must not become a state write, got %+v", result)
	}
}

func TestApplyCallsRevalidatesConfirmedCommands(t *testing.T) {
	engine := scriptedEngine(Response{})
	valid := FunctionCall{Name: "set_power", Arguments: map[string]interface{}{"device": "lamp", "action": "on"}}

	result := engine.ApplyCalls([]FunctionCall{valid}, lampDevices())
	if !result.Applied || len(result.Actions) != 1 || result.Actions[0].State["on"] != true {
		t.Fatalf("valid confirmed call must apply, got %+v", result)
	}

	for _, call := range []FunctionCall{
		{Name: "reboot_lamp", Arguments: map[string]interface{}{"device": "lamp", "on": true}},
		{Name: "get_state", Arguments: map[string]interface{}{"device": "lamp"}},
		{Name: "set_power", Arguments: map[string]interface{}{"device": "stranger", "action": "on"}},
	} {
		if r := engine.ApplyCalls([]FunctionCall{call}, lampDevices()); r.Applied || len(r.Actions) != 0 {
			t.Fatalf("confirmed call %+v must be refused, got %+v", call, r)
		}
	}

	many := make([]FunctionCall, maxConfirmCalls+1)
	for i := range many {
		many[i] = valid
	}
	if r := engine.ApplyCalls(many, lampDevices()); r.Applied || len(r.Actions) != 0 {
		t.Fatalf("too many confirmed calls must be refused, got %+v", r)
	}
}

func TestPoliteQuestionsNeverWrite(t *testing.T) {
	engine := scriptedEngine(Response{
		Success: true,
		FunctionCalls: []FunctionCall{{
			Name:      "set_power",
			Arguments: map[string]interface{}{"device": "lamp", "action": "on"},
		}},
		Confidence: 0.3,
	})
	for _, text := range []string{
		"Please, is the lamp on?",
		"Hey, is the lamp on?",
		"Can you tell me if the lamp is on?",
		"Tell me the lamp state",
	} {
		if !isStateQuestion(text) {
			t.Errorf("%q should be classified as a state question", text)
		}
		if r := engine.Execute(text, lampDevices()); r.Applied || len(r.Actions) != 0 {
			t.Errorf("%q wrote state, got %+v", text, r)
		}
	}
	for _, text := range []string{"please turn on the lamp", "can you turn on the lamp", "turn on the lamp please"} {
		if isStateQuestion(text) {
			t.Errorf("%q is an action request, not a question", text)
		}
	}
}

func TestSetConfigAppliesNewPolicyWithoutRestart(t *testing.T) {
	response := Response{
		Success: true,
		FunctionCalls: []FunctionCall{{
			Name:      "set_power",
			Arguments: map[string]interface{}{"device": "thermo", "action": "on"},
		}},
		Confidence: 0.3,
	}
	devices := []*DeviceEntry{{
		ID: "thermo", Name: "Hall thermostat", Type: "thermostat", Capabilities: []string{"on"},
	}}

	engine := scriptedEngine(response)
	if result := engine.Execute("turn on the thermostat", devices); result.Applied || len(result.Refused) == 0 {
		t.Fatalf("sensitive device must be refused by default, got %+v", result)
	}

	engine.SetConfig(Config{AllowSensitiveControl: true})
	if result := engine.Execute("turn on the thermostat", devices); !result.Applied || len(result.Actions) != 1 {
		t.Fatalf("sensitive device must apply after the policy change, got %+v", result)
	}
	if !engine.ConfigSnapshot().AllowSensitiveControl {
		t.Fatal("config snapshot must reflect the new policy")
	}
}

func TestAirConditionerSensitiveByDefault(t *testing.T) {
	engine := scriptedEngine(Response{
		Success: true,
		FunctionCalls: []FunctionCall{{
			Name:      "set_power",
			Arguments: map[string]interface{}{"device": "ac", "action": "on"},
		}},
		Confidence: 0.3,
	})
	devices := []*DeviceEntry{{
		ID: "ac", Name: "Hall AC", Type: "air_conditioner", Capabilities: []string{"on"},
	}}

	if result := engine.Execute("turn on the ac", devices); result.Applied || len(result.Refused) == 0 {
		t.Fatalf("air conditioner must be sensitive by default, got %+v", result)
	}
	engine.SetConfig(Config{AllowSensitiveControl: true})
	if result := engine.Execute("turn on the ac", devices); !result.Applied {
		t.Fatalf("air conditioner must apply after opt-in, got %+v", result)
	}
}

func TestResolveDeviceUniquePartialAndAmbiguous(t *testing.T) {
	devices := []*DeviceEntry{
		{ID: "onecta-1", Name: "DaikinAP79545", Type: "air_conditioner"},
		{ID: "hue-1", Name: "Living room lamp", Type: "light"},
		{ID: "hue-2", Name: "Bedside lamp", Type: "light"},
	}

	if got := resolveDevice("Daikin", devices); got == nil || got.ID != "onecta-1" {
		t.Fatalf("unique partial name resolved to %v, want onecta-1", got)
	}
	if got := resolveDevice("lamp", devices); got != nil {
		t.Fatalf("ambiguous partial name resolved to %v, want refusal", got)
	}
	if got := resolveDevice("light", devices); got != nil {
		t.Fatalf("ambiguous type name resolved to %v, want refusal", got)
	}
	if got := resolveDevice("light", []*DeviceEntry{{ID: "hue-1", Name: "Desk lamp", Type: "light"}}); got == nil || got.ID != "hue-1" {
		t.Fatalf("unique type name resolved to %v, want hue-1", got)
	}
}

func TestReadsStillWorkBelowConfidenceFloor(t *testing.T) {
	weather := &DeviceEntry{
		ID: "weather-core", Name: "Weather", Type: "sensor",
		Capabilities: []string{"temperature"},
		State:        map[string]interface{}{"temperature": 14.4},
	}
	engine := scriptedEngine(Response{
		Success: true,
		FunctionCalls: []FunctionCall{{
			Name:      "get_state",
			Arguments: map[string]interface{}{"device": "weather-core"},
		}},
		Confidence: 0.05,
	})

	result := engine.Execute("what's the weather", []*DeviceEntry{weather})
	if len(result.Actions) != 0 || result.Pending {
		t.Fatalf("reads must never write or pend, got %+v", result)
	}
	if !containsStr(result.Response, "14.4") {
		t.Fatalf("response %q missing the reading", result.Response)
	}
}
