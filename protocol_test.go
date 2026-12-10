package main

import (
	"context"
	"strings"
	"testing"
	"time"
)

func TestNodeAPIRefusesProtocolHoldsAndAmbiguousObservations(t *testing.T) {
	for _, tc := range []struct {
		name, fields string
		down         bool
	}{
		{"legacy", "", false},
		{"supported", `,"protocol":{"enforced":true,"blocked":false}`, false},
		{"unenforced", `,"protocol":{"enforced":false,"blocked":false}`, false},
		{"held", `,"protocol":{"enforced":true,"blocked":true,"reason":"untrusted-private-diagnostic"}`, true},
		{"null", `,"protocol":null`, true},
		{"missing boolean", `,"protocol":{"enforced":true}`, true},
		{"string boolean", `,"protocol":{"enforced":true,"blocked":"false"}`, true},
		{"null boolean", `,"protocol":{"enforced":true,"blocked":null}`, true},
		{"case alias", `,"Protocol":{"enforced":true,"blocked":false}`, true},
		{"nested alias", `,"protocol":{"enforced":true,"blocked":false,"Blocked":true}`, true},
		{"duplicate", `,"protocol":{"enforced":true,"blocked":true,"blocked":false}`, true},
		{"policy digest", `,"protocol":{"enforced":true,"blocked":false,"policySha256":"` + strings.Repeat("1", 64) + `"}`, false},
		{"malformed policy digest", `,"protocol":{"enforced":true,"blocked":false,"policySha256":"private-diagnostic"}`, true},
		{"aliased policy digest", `,"protocol":{"enforced":true,"blocked":false,"PolicySha256":"` + strings.Repeat("1", 64) + `"}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := serve(t, 200, func() string { return `{"l2":{"chainId":7340470}` + tc.fields + `}` })
			p := NewProber(srv.URL, "", "", "", "", time.Second)
			r := p.Check(context.Background(), component(p, "zvm-api"))
			if (r.Status == Down) != tc.down {
				t.Fatalf("unexpected protocol status: %s %s", r.Status, r.Detail)
			}
			if strings.Contains(r.Detail, "private-diagnostic") || strings.Contains(r.Detail, srv.URL) {
				t.Fatal("untrusted protocol reason or endpoint disclosed")
			}
		})
	}
}

func TestAgreementProtocolHoldsNeverReplaceTheDurableAnchor(t *testing.T) {
	for _, fault := range []string{"protocol-hold", "protocol-late-hold"} {
		t.Run(fault, func(t *testing.T) {
			p, nodes, _ := agreementProber(t, 12, 10)
			c := component(p, "node-agreement")
			if r := p.Check(context.Background(), c); r.Status != OK {
				t.Fatal(r.Detail)
			}
			before := checkpointSnapshot(t, p.agreement.store)
			anchor := p.agreement.last
			for _, node := range nodes {
				node.mu.Lock()
				node.head = 14
				node.releases = 0
				node.mu.Unlock()
			}
			nodes[1].mu.Lock()
			nodes[1].fault = fault
			nodes[1].mu.Unlock()
			if r := p.Check(context.Background(), c); r.Status != Down || strings.Contains(r.Detail, "private-diagnostic") {
				t.Fatalf("held protocol accepted: %s %s", r.Status, r.Detail)
			}
			if checkpointSnapshot(t, p.agreement.store) != before || p.agreement.last != anchor {
				t.Fatal("protocol failure advanced a checkpoint")
			}
		})
	}
}
