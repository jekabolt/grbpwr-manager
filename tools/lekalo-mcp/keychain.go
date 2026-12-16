package main

import (
	"errors"
	"os/exec"
	"strings"
)

// The root session token lives in the macOS login Keychain, one item per API host:
// service "lekalo-mcp", account = the API base url. No password is ever stored.
const keychainService = "lekalo-mcp"

func keychainGet(account string) (string, error) {
	out, err := exec.Command("security", "find-generic-password", "-s", keychainService, "-a", account, "-w").Output()
	if err != nil {
		return "", errors.New("no stored session")
	}
	return strings.TrimSpace(string(out)), nil
}

func keychainSet(account, secret string) error {
	out, err := exec.Command("security", "add-generic-password", "-U", "-s", keychainService, "-a", account,
		"-l", "lekalo MCP session", "-w", secret).CombinedOutput()
	if err != nil {
		return errors.New("keychain: " + strings.TrimSpace(string(out)))
	}
	return nil
}

func keychainDelete(account string) error {
	return exec.Command("security", "delete-generic-password", "-s", keychainService, "-a", account).Run()
}
