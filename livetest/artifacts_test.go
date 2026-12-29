// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 James Braid

package livetest

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
)

var (
	secretsMu sync.Mutex
	secrets   []string
	secretKey = regexp.MustCompile(`(?i)pass|secret|token|psk|private_key|api_key|^x_`)
)

// mask keeps a value out of the job log and the artifacts.
func mask(value string) {
	if value == "" {
		return
	}
	secretsMu.Lock()
	defer secretsMu.Unlock()
	for _, known := range secrets {
		if known == value {
			return
		}
	}
	secrets = append(secrets, value)
	if os.Getenv("GITHUB_ACTIONS") != "" {
		fmt.Println("::add-mask::" + value)
	}
}

// scrub cuts known secrets from text, and from JSON every string under a key
// that names one.
func scrub(text string) string {
	var doc any
	if json.Unmarshal([]byte(text), &doc) == nil {
		redact(doc)
		if out, err := json.MarshalIndent(doc, "", " "); err == nil {
			text = string(out)
		}
	}
	secretsMu.Lock()
	defer secretsMu.Unlock()
	for _, s := range secrets {
		text = strings.ReplaceAll(text, s, "[redacted]")
	}
	return text
}

func redact(v any) {
	switch v := v.(type) {
	case map[string]any:
		for k, child := range v {
			if _, ok := child.(string); ok && secretKey.MatchString(k) {
				v[k] = "[redacted]"
			} else {
				redact(child)
			}
		}
	case []any:
		for _, child := range v {
			redact(child)
		}
	}
}

// artifact saves one numbered file for the test, kept by CI when it fails.
func (s *Sandbox) artifact(name, content string) {
	s.steps++
	dir := filepath.Join(artifactRoot, strings.ReplaceAll(s.t.Name(), "/", "_"))
	err := os.MkdirAll(dir, 0o700)
	if err == nil {
		err = os.WriteFile(filepath.Join(dir, fmt.Sprintf("%02d-%s", s.steps, name)), []byte(scrub(content)), 0o600)
	}
	if err != nil {
		s.t.Logf("artifact %s: %v", name, err)
	}
}

// keep saves the module of a failed test.
func (s *Sandbox) keep() {
	if !s.t.Failed() {
		return
	}
	for name, content := range s.Files() {
		s.artifact(name, content)
	}
}
