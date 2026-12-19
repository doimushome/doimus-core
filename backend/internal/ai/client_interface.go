package ai

// ClientInterface abstracts the Needle inference engine. ClientMock is used in
// regular Go tests; production builds use ClientReal through the Cactus C API.
//
// At runtime, Engine.SetClient() installs whichever was compiled.
type ClientInterface interface {
	// Complete sends text+tools to Needle and returns the classification result.
	Complete(text string, tools []ToolDef, context string) (*Response, error)

	// Close releases resources held by the client.
	Close()
}

// Response is the JSON output from Needle's tool-calling path.
type Response struct {
	Success         bool           `json:"success"`
	Error           string         `json:"error"`
	Type            string         `json:"type"`
	FunctionCalls   []FunctionCall `json:"function_calls,omitempty"`
	SuppressedCalls []FunctionCall `json:"suppressed_calls,omitempty"`
	Confidence      float64        `json:"confidence"`
	Reasoning       string         `json:"reasoning"`
	PrefillTPS      float64        `json:"prefill_tps"`
	DecodeTPS       float64        `json:"decode_tps"`
	PeakRAMMB       float64        `json:"peak_ram_mb"`
}
