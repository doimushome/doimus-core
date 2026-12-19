//go:build needle_cgo

package ai

/*
#cgo CFLAGS: -I/opt/cactus/lib
#cgo LDFLAGS: -L/opt/cactus/lib -lcactus -lc++ -lc++abi -lm -lpthread
#include <stdlib.h>
#include <cactus.h>
*/
import "C"

import (
	"encoding/json"
	"fmt"
	"os"
	"sync"
	"unsafe"
)

const responseBufferSize = 64 * 1024

var cactusMu sync.Mutex

// ClientReal wraps the process-global Cactus engine.
type ClientReal struct{}

func NewClient(modelPath string) (*ClientReal, error) {
	if err := EnsureModel(modelPath); err != nil {
		return nil, fmt.Errorf("Needle model unavailable: %w", err)
	}

	model, err := os.ReadFile(modelPath)
	if err != nil {
		return nil, fmt.Errorf("read Needle model: %w", err)
	}
	if len(model) == 0 {
		return nil, fmt.Errorf("Needle model is empty")
	}

	cactusMu.Lock()
	defer cactusMu.Unlock()

	if result := C.cactus_load((*C.uchar)(unsafe.Pointer(&model[0])), C.ulonglong(len(model))); result < 0 {
		return nil, fmt.Errorf("load Needle model: %s", cactusLastError())
	}
	if C.cactus_models()&C.CACTUS_TEXT == 0 {
		return nil, fmt.Errorf("loaded model does not support text inference")
	}
	return &ClientReal{}, nil
}

func (c *ClientReal) Complete(text string, tools []ToolDef, context string) (*Response, error) {
	cactusMu.Lock()
	defer cactusMu.Unlock()

	toolsJSON, err := json.Marshal(tools)
	if err != nil {
		return nil, fmt.Errorf("encode Needle tools: %w", err)
	}

	systemPrompt := "Map each explicit home action to exactly one declared call. Never guess missing targets or values."
	if context != "" {
		systemPrompt += "\n" + context
	}

	systemPtr := C.CString(systemPrompt)
	defer C.free(unsafe.Pointer(systemPtr))

	toolsPtr := C.CString(string(toolsJSON))
	defer C.free(unsafe.Pointer(toolsPtr))

	textPtr := C.CString(text)
	defer C.free(unsafe.Pointer(textPtr))

	C.cactus_reset()
	if result := C.cactus_init(systemPtr, toolsPtr, nil); result < 0 {
		return nil, fmt.Errorf("initialize Needle tools: %s", cactusLastError())
	}

	buffer := make([]byte, responseBufferSize)
	if result := C.cactus_complete(
		textPtr,
		nil,
		0,
		128,
		(*C.char)(unsafe.Pointer(&buffer[0])),
		C.int(len(buffer)),
	); result < 0 {
		return nil, fmt.Errorf("complete with Needle: %s", cactusLastError())
	}

	// The engine writes a NUL-terminated JSON envelope; the return is a
	// status, not a length. Scan for the terminator inside the buffer
	// instead of slicing by the return value.
	end := -1
	for i, b := range buffer {
		if b == 0 {
			end = i
			break
		}
	}
	if end < 0 {
		return nil, fmt.Errorf("Needle response exceeds buffer (%d)", len(buffer))
	}
	if end == 0 {
		return nil, fmt.Errorf("Needle returned empty response")
	}

	var resp Response
	if err := json.Unmarshal(buffer[:end], &resp); err != nil {
		return nil, fmt.Errorf("parse Needle response: %w", err)
	}
	if !resp.Success {
		return nil, fmt.Errorf("Needle inference failed: %s", resp.Error)
	}
	return &resp, nil
}

func (c *ClientReal) Close() {
	cactusMu.Lock()
	defer cactusMu.Unlock()
	C.cactus_reset()
}

func DefaultClient(modelPath string) (ClientInterface, error) {
	return NewClient(modelPath)
}

func cactusLastError() string {
	if value := C.cactus_last_error(); value != nil {
		return C.GoString(value)
	}
	return "unknown Cactus error"
}
