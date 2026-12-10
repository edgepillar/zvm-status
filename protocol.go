package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"strings"
)

// Node protocol state is an observation, not an authenticated runtime proof.
// Legacy replies may omit it. Present state must be unambiguous, and a hold
// cannot be hidden by a working chain ID or common historical finalized block.
func nodeProtocolObservation(info map[string]json.RawMessage) error {
	for key := range info {
		if strings.EqualFold(key, "protocol") && key != "protocol" {
			return errors.New("node protocol observation is ambiguous")
		}
	}
	raw, present := info["protocol"]
	if !present {
		return nil
	}
	var fields map[string]json.RawMessage
	if agreementJSON(raw, &fields, false) != nil || fields == nil {
		return errors.New("node protocol observation is invalid")
	}
	for key := range fields {
		if (strings.EqualFold(key, "blocked") && key != "blocked") || (strings.EqualFold(key, "enforced") && key != "enforced") {
			return errors.New("node protocol observation is ambiguous")
		}
	}
	for _, key := range []string{"enforced", "blocked"} {
		value := string(bytes.TrimSpace(fields[key]))
		if value != "true" && value != "false" {
			return errors.New("node protocol observation is incomplete")
		}
	}
	if string(bytes.TrimSpace(fields["blocked"])) == "true" {
		return errors.New("node reports a protocol hold")
	}
	return nil
}
