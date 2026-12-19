package main

import (
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/doimus/backend/config"
)

// runPinCommand implements the host-local pairing code recovery commands:
//
//	doimus pin         print the current pairing code
//	doimus pin reset   generate a new pairing code
//
// Both operate directly on the data directory and never start the hub, so they
// remain usable when the stored session has been rejected and the code is lost.
// They require local (console/SSH) access to the hub, which is the recoverable
// trust boundary: no authentication is possible at this point by definition.
func runPinCommand(args []string) error {
	if len(args) == 0 {
		return showPin()
	}
	if len(args) == 1 && args[0] == "reset" {
		return resetPin()
	}
	return fmt.Errorf("usage: doimus pin [reset]")
}

func showPin() error {
	pin, err := os.ReadFile(config.PinFilePath())
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("no pairing code on file (%s missing).\n"+
				"The hub stores only a bcrypt hash, so a code that was never written cannot be recovered.\n"+
				"Run `doimus pin reset` to issue a new one.", config.PinFilePath())
		}
		return err
	}
	fmt.Println(strings.TrimSpace(string(pin)))
	return nil
}

func resetPin() error {
	if _, err := os.Stat(config.ConfigFilePath()); err != nil {
		return fmt.Errorf("config not found at %s — start the hub once before resetting the pairing code", config.ConfigFilePath())
	}

	pin, err := config.GeneratePIN()
	if err != nil {
		return fmt.Errorf("generate pin: %w", err)
	}

	hash, err := config.HashPIN(pin)
	if err != nil {
		return fmt.Errorf("hash pin: %w", err)
	}

	if err := config.SetPinHash(hash); err != nil {
		return err
	}
	if err := config.WritePinFile(pin); err != nil {
		return err
	}

	fmt.Printf("New pairing code: %s\n\n", pin)
	fmt.Printf("Saved to %s\n", config.PinFilePath())
	fmt.Println("Devices, automations and plugin settings are untouched.")
	fmt.Println("Restart the hub to apply the new code.")
	return nil
}
