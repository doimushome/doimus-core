package ai

import (
	"fmt"
	"strings"
	"sync"
	"time"
)

// MinExecuteConfidence is calibrated against the local Needle model: clear
// tool calls score 0.17–0.57 while suppressed guesses stay below 0.12. Cactus's
// own function_calls/suppressed_calls split is the primary gate; this floor
// only discards noise below the model's useful range.
const MinExecuteConfidence = 0.15

var politeOpeners = map[string]bool{"please": true, "hey": true, "ok": true, "well": true, "so": true, "now": true}

// Engine is the single entry point for AI classification.
// It owns the Needle client, tool set management, and conversation history.
type Engine struct {
	mu       sync.RWMutex
	client   ClientInterface // nil until loaded
	warmed   bool            // startup warmup inference completed
	messages []Message       // bounded ring buffer (maxMessages)
	log      LogFn

	// configMu is separate from mu so a policy change is not blocked by a
	// long-running inference, which holds mu for the whole model call.
	configMu sync.RWMutex
	config   Config
}

// New creates an uninitialized engine. Call Start() to load the model.
func New(cfg Config, log LogFn) *Engine {
	// Engines that never run a startup warmup (mocks, ad-hoc test callers) are
	// ready as soon as they get a client. The hub marks itself cold until its
	// warmup turn succeeds, so its status endpoint stays truthful.
	return &Engine{config: cfg, log: log, warmed: true}
}

// SetConfig updates the control policy at runtime. The caller persists the
// setting before calling this so disk and memory cannot disagree.
func (e *Engine) SetConfig(cfg Config) {
	e.configMu.Lock()
	defer e.configMu.Unlock()
	e.config = cfg
}

// ConfigSnapshot returns the current control policy.
func (e *Engine) ConfigSnapshot() Config {
	e.configMu.RLock()
	defer e.configMu.RUnlock()
	return e.config
}

// SetClient installs a ready-to-use Needle client. Called during startup after model loads.
func (e *Engine) SetClient(c ClientInterface) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.client = c
}

// MarkCold marks the engine as waiting for its startup warmup turn.
func (e *Engine) MarkCold() {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.warmed = false
}

// MarkWarm records that the startup warmup inference completed successfully.
func (e *Engine) MarkWarm() {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.warmed = true
}

// ResetHistory drops the conversation history. Used after the startup
// warmup turn so the throwaway exchange never enters real context.
func (e *Engine) ResetHistory() {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.messages = nil
}

// Ready reports whether the model has loaded and finished its startup warmup.
func (e *Engine) Ready() bool {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.client != nil && e.warmed
}

// Classify extracts intent from natural language text using Needle.
func (e *Engine) Classify(text string, tools []ToolDef, devices []*DeviceEntry) (Intent, error) {
	e.mu.Lock()
	defer e.mu.Unlock()

	if e.client == nil {
		return Intent{}, fmt.Errorf("AI engine not initialized")
	}

	// Build context from recent conversation history plus the compact
	// device list. Devices ride as cheap text, not as tools, so the static
	// prefix stays under the model context budget at any fleet size.
	ctxText := e.historyContext()
	if summary := deviceSummary(devices); summary != "" {
		if ctxText != "" {
			ctxText += "\n"
		}
		ctxText += summary
	}

	started := time.Now()
	response, err := e.client.Complete(text, tools, ctxText)
	elapsed := time.Since(started)
	if err != nil {
		return Intent{}, fmt.Errorf("Needle classify: %w", err)
	}
	if e.log != nil && elapsed > 5*time.Second {
		e.log("ai classify slow", "elapsed_ms", elapsed.Milliseconds(), "prefill_tps", response.PrefillTPS, "decode_tps", response.DecodeTPS)
	}

	// Store in history bounded ring.
	e.addHistory(Message{Role: "user", Content: text})
	if response.Reasoning != "" {
		e.addHistory(Message{Role: "assistant", Content: response.Reasoning})
	}

	return Intent{
		FunctionCalls:   response.FunctionCalls,
		SuppressedCalls: response.SuppressedCalls,
		Confidence:      response.Confidence,
		Reasoning:       response.Reasoning,
	}, nil
}

// Execute calls Classify, validates each proposed command through guards,
// applies confidence gating, and returns the final result.
//
// Confidence gating:
//   - confidence >= threshold AND a guard passes → Applied=true
//   - confidence < threshold AND commands exist → Pending=true (ask user)
//   - no function_calls, only suppressed → refused with explanation
//   - any guard rejects → individual refs collected, applied=false if all rejected
func (e *Engine) Execute(text string, devices []*DeviceEntry) ExecutionResult {
	tools := BuildToolSet(devices)

	intent, err := e.Classify(text, tools, devices)
	if err != nil {
		return ExecutionResult{Error: err.Error()}
	}

	// Handle empty results: Needle returned nothing actionable.
	if len(intent.FunctionCalls) == 0 && len(intent.SuppressedCalls) > 0 {
		return ExecutionResult{
			Response:   "I don't understand that as a device command.",
			Confidence: intent.Confidence,
		}
	}
	if len(intent.FunctionCalls) == 0 {
		return ExecutionResult{
			Response:   "Nothing matched.",
			Confidence: intent.Confidence,
		}
	}

	// Confidence below the model's useful range → propose without executing.
	// Reads are exempt: a get_state call changes nothing, so there is nothing
	// to confirm.
	if intent.Confidence < MinExecuteConfidence && len(intent.FunctionCalls) > 0 && !onlyReads(intent.FunctionCalls) {
		if e.log != nil {
			e.log("ai command below confidence floor", "confidence", intent.Confidence, "calls", len(intent.FunctionCalls))
		}
		return ExecutionResult{
			Commands:   intent.FunctionCalls,
			Pending:    true,
			Confidence: intent.Confidence,
			Response:   formatConfirmation(intent),
		}
	}

	// High confidence → validate through security guards, execute passing ones.
	// get_state calls never write: they render the stored readings as the
	// answer and skip the guard path entirely.
	applied, actions, refused, readAnswers := e.vetCalls(intent.FunctionCalls, devices, isStateQuestion(text))

	// If everything was refused, tell the user instead of saying "Done."
	if len(refused) > 0 && len(applied) == 0 {
		return ExecutionResult{
			Confidence: intent.Confidence,
			Refused:    refused,
			Response:   "I can't do that yet. " + refused[0] + ".",
		}
	}
	// Read-only answers need no device writes: return the rendered
	// readings directly without the applied/pending machinery.
	if len(readAnswers) > 0 && len(actions) == 0 {
		return ExecutionResult{
			Commands:   applied,
			Confidence: intent.Confidence,
			Response:   joinAnswers(readAnswers),
		}
	}
	if len(refused) > 0 {
		return ExecutionResult{
			Commands:   applied,
			Actions:    actions,
			Applied:    true,
			Confidence: intent.Confidence,
			Refused:    refused,
			Response:   formatResponse(Intent{FunctionCalls: applied, Reasoning: intent.Reasoning}),
		}
	}

	return ExecutionResult{
		Commands:   applied,
		Actions:    actions,
		Applied:    true,
		Confidence: intent.Confidence,
		Response:   formatResponse(intent),
	}
}

const maxConfirmCalls = 10

// ApplyCalls vets already-proposed calls without inference. It backs the
// explicit confirm path: the model is never re-run, and every call still goes
// through the same device/capability/value guards as a high-confidence turn.
func (e *Engine) ApplyCalls(calls []FunctionCall, devices []*DeviceEntry) ExecutionResult {
	if len(calls) == 0 {
		return ExecutionResult{Response: "Nothing to confirm."}
	}
	if len(calls) > maxConfirmCalls {
		return ExecutionResult{Response: "Too many actions to confirm."}
	}
	writable := make([]FunctionCall, 0, len(calls))
	for _, fc := range calls {
		if fc.Name == "get_state" {
			return ExecutionResult{Response: "Only changes can be confirmed."}
		}
		writable = append(writable, fc)
	}

	applied, actions, refused, _ := e.vetCalls(writable, devices, false)
	if len(actions) == 0 {
		return ExecutionResult{Refused: refused, Response: "I can't do that yet. " + refused[0] + "."}
	}
	return ExecutionResult{
		Commands:   applied,
		Actions:    actions,
		Applied:    true,
		Confidence: 1,
		Refused:    refused,
		Response:   formatResponse(Intent{FunctionCalls: applied}),
	}
}

// vetCalls resolves reads and validates writes against the current policy.
func (e *Engine) vetCalls(calls []FunctionCall, devices []*DeviceEntry, question bool) ([]FunctionCall, []Command, []string, []string) {
	applied := make([]FunctionCall, 0, len(calls))
	actions := make([]Command, 0, len(calls))
	refused := make([]string, 0)
	readAnswers := make([]string, 0)
	byID := buildDeviceMap(devices)

	for _, fc := range calls {
		// The local model sometimes turns "is the lamp on?" into a power write.
		// A state question can only read: never actuate on those turns.
		if question && fc.Name != "get_state" {
			refused = append(refused, "That sounds like a question, so I only report state.")
			continue
		}
		if fc.Name == "get_state" {
			if answer, ok := renderState(fc, byID, devices); ok {
				readAnswers = append(readAnswers, answer)
				applied = append(applied, fc)
			} else {
				refused = append(refused, "I don't know that device.")
			}
			continue
		}
		cmd := translateToCmd(fc, devices)
		vetted := Validate(cmd, e.ConfigSnapshot(), &deviceRegistryWrapper{devices: byID})
		if !vetted.Ok {
			refused = append(refused, vetted.Reason)
			if e.log != nil {
				e.log("ai command refused", "reason", vetted.Reason, "device_id", cmd.DeviceID)
			}
			continue
		}
		applied = append(applied, fc)
		actions = append(actions, Command{DeviceID: cmd.DeviceID, State: vetted.State})
	}
	return applied, actions, refused, readAnswers
}

// isStateQuestion detects turns that ask about state rather than request an
// action. "Can you turn on..." is a request, so only the leading question
// words that actually ask for information are treated as reads.
func isStateQuestion(text string) bool {
	words := strings.Fields(strings.ToLower(text))
	// "Please, is the lamp on?" is a question; "please turn on the lamp" is not.
	for len(words) > 1 && politeOpeners[strings.TrimRight(words[0], ",?")] {
		words = words[1:]
	}
	if len(words) == 0 {
		return false
	}
	first := strings.TrimRight(words[0], "?,")
	switch first {
	case "is", "are", "was", "were", "what", "how", "why", "when", "where", "which", "who", "does", "do", "did", "has", "have":
		return true
	case "tell", "say":
		return len(words) > 1 && words[1] == "me"
	case "can", "could", "would":
		return len(words) > 2 && words[1] == "you" && (words[2] == "tell" || words[2] == "say")
	}
	return false
}

// onlyReads reports whether every proposed call is a side-effect-free read.
func onlyReads(calls []FunctionCall) bool {
	if len(calls) == 0 {
		return false
	}
	for _, fc := range calls {
		if fc.Name != "get_state" {
			return false
		}
	}
	return true
}

func (e *Engine) historyContext() string {
	if len(e.messages) == 0 {
		return ""
	}
	ctx := "Recent conversation:\n"
	start := len(e.messages) - min(10, len(e.messages))
	for i := start; i < len(e.messages); i++ {
		msg := e.messages[i]
		prefix := "User: "
		if msg.Role == "assistant" {
			prefix = "Assistant: "
		}
		ctx += prefix + msg.Content + "\n"
	}
	return ctx
}

func (e *Engine) addHistory(m Message) {
	e.messages = append(e.messages, m)
	if len(e.messages) > maxMessages {
		e.messages = e.messages[len(e.messages)-maxMessages:]
	}
}

// deviceRegistryWrapper adapts a flat device slice to the Devices interface.
type deviceRegistryWrapper struct {
	devices map[string]*DeviceEntry
}

func (w *deviceRegistryWrapper) Get(id string) (*DeviceEntry, bool) {
	d, ok := w.devices[id]
	return d, ok
}

func (w *deviceRegistryWrapper) List() []*DeviceEntry {
	result := make([]*DeviceEntry, 0, len(w.devices))
	for _, d := range w.devices {
		result = append(result, d)
	}
	return result
}

func buildDeviceMap(devices []*DeviceEntry) map[string]*DeviceEntry {
	m := make(map[string]*DeviceEntry, len(devices))
	for _, d := range devices {
		m[d.ID] = d
	}
	return m
}
