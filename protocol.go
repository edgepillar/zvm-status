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
	_, err := readProtocolObservation(info)
	return err
}

type protocolObservation struct {
	enforced     bool
	policySHA256 string
}

func readProtocolObservation(info map[string]json.RawMessage) (protocolObservation, error) {
	var observation protocolObservation
	for key := range info {
		if strings.EqualFold(key, "protocol") && key != "protocol" {
			return observation, errors.New("node protocol observation is ambiguous")
		}
	}
	raw, present := info["protocol"]
	if !present {
		return observation, nil
	}
	var fields map[string]json.RawMessage
	if agreementJSON(raw, &fields, false) != nil || fields == nil {
		return observation, errors.New("node protocol observation is invalid")
	}
	for key := range fields {
		for _, field := range []string{"enforced", "blocked", "policySha256"} {
			if strings.EqualFold(key, field) && key != field {
				return observation, errors.New("node protocol observation is ambiguous")
			}
		}
	}
	for _, key := range []string{"enforced", "blocked"} {
		value := string(bytes.TrimSpace(fields[key]))
		if value != "true" && value != "false" {
			return observation, errors.New("node protocol observation is incomplete")
		}
	}
	if string(bytes.TrimSpace(fields["blocked"])) == "true" {
		return observation, errors.New("node reports a protocol hold")
	}
	observation.enforced = string(bytes.TrimSpace(fields["enforced"])) == "true"
	if raw, present := fields["policySha256"]; present {
		if json.Unmarshal(raw, &observation.policySHA256) != nil || !agreementDigest(observation.policySHA256) {
			return observation, errors.New("node protocol policy fingerprint is invalid")
		}
	}
	return observation, nil
}

// The release manifest has already matched its independently accepted digest.
// Select the exact policy file entry that the Node release loader uses.
func agreementProtocolPolicy(files []map[string]json.RawMessage) (string, error) {
	var pin string
	for _, file := range files {
		var id string
		if json.Unmarshal(file["id"], &id) != nil || id == "" {
			return "", errors.New("invalid pinned release file inventory")
		}
		if id != "protocol-activation-policy" {
			continue
		}
		var kind string
		if pin != "" || json.Unmarshal(file["kind"], &kind) != nil || kind != "config" ||
			json.Unmarshal(file["sha256"], &pin) != nil || !agreementDigest(pin) {
			return "", errors.New("invalid pinned protocol policy file")
		}
	}
	return pin, nil
}
