//go:build !windows

package main

import (
	"encoding/base64"
	"strings"
)

const dpapiPrefix = "b64:"

func protectSecret(plain string) (string, error) {
	if plain == "" {
		return "", nil
	}
	return dpapiPrefix + base64.StdEncoding.EncodeToString([]byte(plain)), nil
}

func unprotectSecret(stored string) (string, error) {
	if stored == "" {
		return "", nil
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(stored, dpapiPrefix))
	if err != nil {
		return "", err
	}
	return string(raw), nil
}
