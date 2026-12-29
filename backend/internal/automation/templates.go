package automation

// BuiltInTemplates returns a slice of built-in AutomationRule templates.
// Each template has Metadata.IsTemplate=true and placeholder device IDs.
// These are returned read-only and are never persisted directly.
func BuiltInTemplates() []*AutomationRule {
	templates := []struct {
		name       string
		when       When
		conditions []When
		then       []ThenAction
	}{
		{
			name: "The Night Watchman",
			when: When{Type: "time", Time: "22:00"},
			then: []ThenAction{
				{DeviceType: "light", State: map[string]any{"on": true, "brightness": 20}},
			},
		},
		{
			name: "Nobody's Home",
			when: When{Type: "device_state", DeviceID: "device_placeholder_1", Key: "motion", Change: "becomes", Value: false},
			then: []ThenAction{
				{DeviceIDs: []string{"device_placeholder_2"}, State: map[string]any{"cleaning": true}},
				{DeviceIDs: []string{"device_placeholder_3"}, State: map[string]any{"target_temp": 18.0}},
			},
		},
		{
			name: "The Temperature Argument",
			when: When{Type: "device_state", DeviceID: "device_placeholder_1", Key: "temperature", Change: "below", Value: 18.0},
			then: []ThenAction{
				{DeviceIDs: []string{"device_placeholder_3"}, State: map[string]any{"target_temp": 21.0}},
			},
		},
		{
			name: "Sleeping In",
			when: When{Type: "time", Time: "09:00", Days: []string{"sat", "sun"}},
			then: []ThenAction{
				{DeviceType: "blind", State: map[string]any{"position": 0}},
				{DeviceType: "light", State: map[string]any{"on": false}},
			},
		},
		{
			name: "Sunset Shade",
			when: When{Type: "sunset"},
			then: []ThenAction{
				{DeviceType: "blind", MatchDeviceMeta: map[string]any{"sun_exposure": "west"}, State: map[string]any{"position": 0}},
				{DeviceType: "blind", MatchDeviceMeta: map[string]any{"sun_exposure": "south"}, State: map[string]any{"position": 0}},
			},
		},
		{
			name: "The Scorcher",
			when: When{Type: "device_state", DeviceType: "temperature_sensor", Key: "temperature", Change: "above", Value: 30.0, MatchMeta: map[string]any{"location": "outdoor"}},
			then: []ThenAction{
				{DeviceType: "blind", MatchDeviceMeta: map[string]any{"sun_exposure": "west"}, State: map[string]any{"position": 0}},
				{DeviceType: "blind", MatchDeviceMeta: map[string]any{"sun_exposure": "south"}, State: map[string]any{"position": 0}},
				{DeviceType: "thermostat", State: map[string]any{"target_temp": 24.0}},
				{DeviceType: "air_conditioner", State: map[string]any{"target_temp": 24.0}},
			},
		},
		{
			name: "Close All Blinds at Night",
			when: When{Type: "time", Time: "22:00"},
			then: []ThenAction{
				{DeviceType: "blind", State: map[string]any{"position": 0}},
			},
		},
		{
			name: "Open Blinds at Sunrise",
			when: When{Type: "sunrise"},
			then: []ThenAction{
				{DeviceType: "blind", MatchDeviceMeta: map[string]any{"orientation": "east"}, State: map[string]any{"position": 100}},
			},
		},
		{
			name: "Water Plants When Dry",
			when: When{Type: "device_state", DeviceID: "", DeviceType: "humidity_sensor", Key: "humidity", Change: "below", Value: 30.0, MatchMeta: map[string]any{"zone": "plant"}},
			then: []ThenAction{
				{DeviceType: "valve", State: map[string]any{"on": true}, MatchDeviceMeta: map[string]any{"zone": "plant"}},
			},
		},
		{
			// Sends nothing when every contact is closed, so it stays silent on a
			// quiet night. The editor stamps the phone's timezone on save, which
			// is what the cron actually uses.
			name: "Night Check",
			when: When{Type: "time", Time: "23:00"},
			then: []ThenAction{
				{Type: "report_state", Report: &ReportStateAction{Key: "contact", Value: true}},
			},
		},
		{
			// The people-at-home virtual sensor counts every device
			// reporting an occupancy capability. The editor swaps the
			// placeholder for the hub's "people-at-home" device.
			name: "Someone's Home",
			when: When{Type: "device_state", DeviceID: "device_placeholder_1", Key: "people_home", Change: "above", Value: 0},
			then: []ThenAction{
				{DeviceType: "light", State: map[string]any{"on": true}},
			},
		},
		{
			name: "Everyone's Out",
			when: When{Type: "device_state", DeviceID: "device_placeholder_1", Key: "people_home", Change: "becomes", Value: 0},
			then: []ThenAction{
				{DeviceIDs: []string{"device_placeholder_2"}, State: map[string]any{"target_temp": 18.0}},
			},
		},
		{
			// Placeholder 1 is "people-at-home", placeholder 2 the alarm panel.
			// The notify carries an action button: the hub mints a one-shot token
			// and arming happens when the user taps "Arm the alarm".
			name: "Arm the alarm when you leave",
			when: When{Type: "device_state", DeviceID: "device_placeholder_1", Key: "people_home", Change: "becomes", Value: 0, ForMinutes: 5},
			conditions: []When{
				{Type: "device_state", DeviceID: "device_placeholder_2", Key: "on", Change: "becomes", Value: false},
			},
			then: []ThenAction{
				{Type: "notify", Notify: &NotifyAction{
					Title: "Arm the alarm?",
					Body:  "Nobody has been home for 5 minutes and the alarm is off.",
					Actions: []NotifyActionButton{
						{Title: "Arm the alarm", DeviceIDs: []string{"device_placeholder_2"}, State: map[string]any{"on": true}},
					},
				}},
			},
		},
		{
			name: "EV charge started — set starting level",
			when: When{Type: "device_state", DeviceID: "device_placeholder_1", Key: "charging", Change: "becomes", Value: true},
			conditions: []When{{Type: "device_state", DeviceID: "device_placeholder_1", Key: "baseline_known", Change: "becomes", Value: false}},
			then: []ThenAction{
				{Type: "notify", Notify: &NotifyAction{Title: "EV charging started", Body: "What was the battery level when you plugged in? Open Doimus to set it — we'll alert you at 80% and 100%."}},
			},
		},
		{
			name: "EV reached 80%",
			when: When{Type: "device_state", DeviceID: "device_placeholder_1", Key: "alert_80", Change: "becomes", Value: true},
			then: []ThenAction{
				{Type: "notify", Notify: &NotifyAction{Title: "EV charged to 80%", Body: "Unplug or keep going to 100%."}},
			},
		},
		{
			name: "EV fully charged",
			when: When{Type: "device_state", DeviceID: "device_placeholder_1", Key: "alert_100", Change: "becomes", Value: true},
			then: []ThenAction{
				{Type: "notify", Notify: &NotifyAction{Title: "EV charged to 100%", Body: "Charge complete."}},
			},
		},
		{
			name: "Door left open while away",
			when: When{Type: "device_state", DeviceID: "device_placeholder_1", Key: "contact", Change: "becomes", Value: true, ForMinutes: 10},
			conditions: []When{{Type: "device_state", DeviceID: "device_placeholder_2", Key: "people_home", Change: "becomes", Value: 0}},
			then: []ThenAction{
				{Type: "notify", Notify: &NotifyAction{Title: "{{device}} left open", Body: "{{device}} has been open for 10 minutes while nobody is home."}},
			},
		},
		{
			name: "Lock left unlocked",
			when: When{Type: "device_state", DeviceID: "device_placeholder_1", Key: "locked", Change: "becomes", Value: false, ForMinutes: 10},
			conditions: []When{{Type: "device_state", DeviceID: "device_placeholder_2", Key: "people_home", Change: "becomes", Value: 0}},
			then: []ThenAction{
				{Type: "notify", Notify: &NotifyAction{Title: "{{device}} still unlocked", Body: "{{device}} has been unlocked for 10 minutes while nobody is home."}},
				{DeviceType: "lock", State: map[string]any{"locked": true}},
			},
		},
		{
			name: "Doorbell while away",
			when: When{Type: "device_state", DeviceID: "device_placeholder_1", Key: "doorbell", Change: "becomes", Value: true},
			conditions: []When{{Type: "device_state", DeviceID: "device_placeholder_2", Key: "people_home", Change: "becomes", Value: 0}},
			then: []ThenAction{
				{Type: "notify", Notify: &NotifyAction{Title: "{{device}} rang", Body: "Someone pressed {{device}} at {{time}} while nobody was home."}},
			},
		},
	}

	rules := make([]*AutomationRule, 0, len(templates))
	for _, t := range templates {
		rules = append(rules, &AutomationRule{
			Name:       t.name,
			Enabled:    true,
			When:       t.when,
			Conditions: t.conditions,
			Then:       t.then,
			Metadata: RuleMetadata{
				Version:      3,
				IsTemplate:   true,
				TemplateName: t.name,
			},
		})
	}
	return rules
}
