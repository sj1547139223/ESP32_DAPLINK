package main

import (
	"bufio"
	"strings"
	"testing"
)

// Piped answers to consecutive prompts must each reach their own prompt.
func TestPromptsShareOneReader(t *testing.T) {
	saved := cliStdin
	defer func() { cliStdin = saved }()
	cliStdin = bufio.NewReader(strings.NewReader("yes\r\nsecret phrase\nno"))

	if err := confirmCLIDestructiveAction("test"); err != nil {
		t.Fatalf("confirm: %v", err)
	}
	if line, ok := readCLILine(); !ok || line != "secret phrase" {
		t.Fatalf("second prompt got %q, %v", line, ok)
	}
	if err := confirmCLIDestructiveAction("test"); err == nil {
		t.Fatal("answer without trailing newline must still be read as a refusal")
	}
	if err := confirmCLIDestructiveAction("test"); err == nil {
		t.Fatal("closed input must not confirm")
	}
}
