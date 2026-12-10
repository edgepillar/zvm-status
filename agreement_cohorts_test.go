package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Preserve the Go vector's epoch/configuration and canonical field ordering,
// change only a synthetic source commit, and sign with fresh fixture-only keys.
// This is not an owner-accepted release or offline source/artifact verification.
func cohortAssertion(t *testing.T, base json.RawMessage, label string) (json.RawMessage, string) {
	t.Helper()
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(base, &fields); err != nil {
		t.Fatal(err)
	}
	var encoded string
	if err := json.Unmarshal(fields["signingMessage"], &encoded); err != nil {
		t.Fatal(err)
	}
	message, err := base64.StdEncoding.Strict().DecodeString(encoded)
	if err != nil {
		t.Fatal(err)
	}
	var body struct {
		Repositories []struct {
			Commit string `json:"commit"`
		} `json:"repositories"`
	}
	if err := json.Unmarshal(bytesAfterDomain(message), &body); err != nil {
		t.Fatal(err)
	}
	old := ""
	for _, r := range body.Repositories {
		if r.Commit != "" {
			old = r.Commit
			break
		}
	}
	if old == "" {
		t.Fatal("fixture source pin unavailable")
	}
	commit := sha256.Sum256([]byte("public synthetic cohort " + label))
	changed := bytes.Replace(message, []byte(`"commit":"`+old+`"`), []byte(`"commit":"`+hex.EncodeToString(commit[:20])+`"`), 1)
	if bytes.Equal(message, changed) {
		t.Fatal("cohort fixture did not change source")
	}
	return signCohortAssertion(t, fields, changed)
}

func signCohortAssertion(t *testing.T, fields map[string]json.RawMessage, changed []byte) (json.RawMessage, string) {
	t.Helper()
	manifest := sha256.Sum256(bytesAfterDomain(changed))
	pin := hex.EncodeToString(manifest[:])
	fields["signingMessage"], _ = json.Marshal(base64.StdEncoding.EncodeToString(changed))
	fields["manifestSha256"], _ = json.Marshal(pin)
	type signature struct {
		Algorithm string `json:"algorithm"`
		KeySHA256 string `json:"keySha256"`
		Value     string `json:"value"`
	}
	var signatures []signature
	for i := 0; i < 2; i++ {
		public, private, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		value := ed25519.Sign(private, changed)
		if !ed25519.Verify(public, changed, value) {
			t.Fatal("fixture signature did not verify")
		}
		key := sha256.Sum256(public)
		signatures = append(signatures, signature{"ed25519", hex.EncodeToString(key[:]), base64.StdEncoding.EncodeToString(value)})
	}
	fields["signatures"], _ = json.Marshal(struct {
		Schema     int         `json:"schema"`
		Signatures []signature `json:"signatures"`
	}{1, signatures})
	raw, err := json.Marshal(fields)
	if err != nil {
		t.Fatal(err)
	}
	return raw, pin
}

func cohortPolicy(t *testing.T, legacy []byte, candidate string) []byte {
	t.Helper()
	var cfg agreementConfig
	if err := json.Unmarshal(legacy, &cfg); err != nil {
		t.Fatal(err)
	}
	cfg.Schema = 2
	cfg.Releases = []agreementRelease{{ID: "predecessor", ManifestSHA256: cfg.Expected.ManifestSHA256}, {ID: "candidate", ManifestSHA256: candidate}}
	cfg.Expected.ManifestSHA256 = ""
	raw, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func cohortFixture(t *testing.T) (*Prober, []*agreementFixture, []byte, json.RawMessage) {
	t.Helper()
	original, nodes, legacy := agreementProber(t, 12, 10)
	candidate, pin := cohortAssertion(t, nodes[0].assertion, "candidate")
	policy := cohortPolicy(t, legacy, pin)
	p := checkpointProber(t, policy, original.agreement.store, true)
	nodes[1].mu.Lock()
	nodes[1].assertion = candidate
	nodes[1].mu.Unlock()
	return p, nodes, policy, candidate
}

func TestAgreementAcceptedCohortsCompareCommonHistoryWithoutForgettingCheckpoint(t *testing.T) {
	p, nodes, _, candidate := cohortFixture(t)
	c := component(p, "node-agreement")
	r := p.Check(context.Background(), c)
	if r.Status != OK || !strings.Contains(r.Detail, "candidate=1, predecessor=1") {
		t.Fatalf("mixed accepted cohorts did not agree: %s %s", r.Status, r.Detail)
	}
	before := *checkpointSaved(t, p)
	nodes[0].mu.Lock()
	nodes[0].assertion = candidate
	nodes[0].mu.Unlock()
	r = p.Check(context.Background(), c)
	if r.Status != OK || !strings.Contains(r.Detail, "candidate=2") || *checkpointSaved(t, p) != before {
		t.Fatal("accepted stable rollout reset or rewrote an unchanged checkpoint")
	}
	nodes[0].mu.Lock()
	nodes[0].head = 14
	nodes[0].mu.Unlock()
	nodes[1].mu.Lock()
	nodes[1].head = 13
	nodes[1].mu.Unlock()
	if r := p.Check(context.Background(), c); r.Status != OK {
		t.Fatal(r.Detail)
	}
	after := checkpointSaved(t, p)
	if after.Block.Number != "0xd" || after.Revision != before.Revision+1 {
		t.Fatal("accepted cohorts did not advance the original scope")
	}
}

func TestAgreementLoadedRollupProtectsTheExistingCheckpoint(t *testing.T) {
	legacy, nodes, policy, _ := cohortFixture(t)
	if r := legacy.Check(context.Background(), component(legacy, "node-agreement")); r.Status != OK {
		t.Fatal(r.Detail)
	}
	before := *checkpointSaved(t, legacy)
	var cfg agreementConfig
	if err := json.Unmarshal(policy, &cfg); err != nil {
		t.Fatal(err)
	}
	cfg.Schema = 3
	cfg.Expected.LoadedRollupSHA256 = strings.Repeat("a", 64)
	policy, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	response := func(chain, digest string) json.RawMessage {
		t.Helper()
		body, err := json.Marshal(map[string]any{
			"schema": 1, "l1ChainId": chain, "l2ChainId": cfg.Expected.ChainID,
			"l2GenesisHash": cfg.Expected.GenesisHash, "loadedRollupSha256": digest,
		})
		if err != nil {
			t.Fatal(err)
		}
		return body
	}
	correct := response("70", cfg.Expected.LoadedRollupSHA256)
	for _, f := range nodes {
		f.mu.Lock()
		requests := f.epochs
		f.loadedEpoch = correct
		f.mu.Unlock()
		if requests != 0 {
			t.Fatal("schema 2 contacted the loaded rollup endpoint")
		}
	}
	p := checkpointProber(t, policy, legacy.agreement.store, false)
	c := component(p, "node-agreement")
	if r := p.Check(context.Background(), c); r.Status != OK ||
		!strings.Contains(r.Detail, "loaded rollup fingerprint matches") ||
		!strings.Contains(r.Detail, "candidate=1, predecessor=1") {
		t.Fatalf("schema 3 did not verify loaded configuration and cohorts: %s", r.Detail)
	}
	if *checkpointSaved(t, p) != before {
		t.Fatal("enabling loaded configuration checks changed the unchanged anchor")
	}
	for _, f := range nodes {
		f.mu.Lock()
		requests := f.epochs
		f.head += 3
		f.mu.Unlock()
		if requests != 2 {
			t.Fatalf("got %d loaded configuration reads, want two", requests)
		}
	}
	anchor := p.agreement.last
	snapshot := checkpointSnapshot(t, p.agreement.store)
	rawDigest := response("70", cfg.Expected.RollupSHA256)
	now := time.Date(2026, 10, 24, 12, 0, 0, 0, time.UTC)
	w := &Watcher{
		prober: p, store: p.agreement.store, mailer: &Mailer{}, comps: []*Component{c},
		every: time.Minute, now: func() time.Time { return now },
	}
	api := w.API()
	for _, tc := range []struct {
		name      string
		first     json.RawMessage
		second    json.RawMessage
		wantReads int
	}{
		{"unavailable", nil, nil, 1},
		{"raw digest in place of loaded digest", rawDigest, nil, 1},
		{"wrong L1 chain", response("69", cfg.Expected.LoadedRollupSHA256), nil, 1},
		{"loaded configuration changed during observation", correct, rawDigest, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := nodes[1]
			f.mu.Lock()
			f.epochs, f.loadedEpoch, f.nextEpoch = 0, tc.first, tc.second
			f.mu.Unlock()
			now = now.Add(w.every)
			w.round(context.Background())
			r := w.last[c.ID]
			f.mu.Lock()
			requests := f.epochs
			f.mu.Unlock()
			if r.Status != Down || !strings.Contains(r.Detail, "loaded rollup observation") || requests != tc.wantReads {
				t.Fatalf("loaded rollup mismatch was not caught after %d reads: %s", requests, r.Detail)
			}
			if p.agreement.last != anchor || checkpointSnapshot(t, p.agreement.store) != snapshot {
				t.Fatal("failed loaded configuration check advanced the checkpoint")
			}
			summary := get(t, api, "/api/summary", "")
			var reported Summary
			if summary.Code != 200 || json.Unmarshal(summary.Body.Bytes(), &reported) != nil ||
				reported.Monitoring.State != "fresh" || reported.Overall != "down" ||
				len(reported.Components) != 1 || reported.Components[0].ID != c.ID || reported.Components[0].Status != "down" {
				t.Fatalf("fresh monitoring hid the agreement failure: %s", summary.Body.String())
			}
		})
	}
	prior := get(t, api, "/api/summary", "")
	now = now.Add(2*w.every + time.Minute)
	expired := get(t, api, "/api/summary", prior.Header().Get("ETag"))
	var reported Summary
	if expired.Code != 200 || json.Unmarshal(expired.Body.Bytes(), &reported) != nil ||
		reported.Monitoring.State != "stale" || reported.Overall != "unknown" ||
		len(reported.Components) != 1 || reported.Components[0].Status != "down" {
		t.Fatalf("expiry did not preserve the last agreement observation: %s", expired.Body.String())
	}
	nodes[1].mu.Lock()
	nodes[1].loadedEpoch, nodes[1].nextEpoch = correct, nil
	nodes[1].mu.Unlock()
	w.round(context.Background())
	recovered := get(t, api, "/api/summary", expired.Header().Get("ETag"))
	if recovered.Code != 200 || json.Unmarshal(recovered.Body.Bytes(), &reported) != nil ||
		reported.Monitoring.State != "fresh" || reported.Overall != "operational" {
		t.Fatalf("a successful round did not restore fresh agreement: %s", recovered.Body.String())
	}
	if got := checkpointSaved(t, p); got.Block.Number != "0xd" || got.Revision != before.Revision+1 {
		t.Fatal("stable loaded configuration did not resume the original checkpoint")
	}
}

func TestAgreementAcceptedCohortChangeWithinObservationPreservesBothAnchors(t *testing.T) {
	p, nodes, _, candidate := cohortFixture(t)
	c := component(p, "node-agreement")
	if r := p.Check(context.Background(), c); r.Status != OK {
		t.Fatal(r.Detail)
	}
	before := checkpointSnapshot(t, p.agreement.store)
	anchor := p.agreement.last
	nodes[0].mu.Lock()
	nodes[0].nextAssertion = candidate
	nodes[0].releases = 0
	nodes[0].mu.Unlock()
	if r := p.Check(context.Background(), c); r.Status != Down || !strings.Contains(r.Detail, "cohort changed during observation") {
		t.Fatalf("within-check cohort replacement was hidden: %s %s", r.Status, r.Detail)
	}
	if checkpointSnapshot(t, p.agreement.store) != before || p.agreement.last != anchor {
		t.Fatal("cohort instability replaced a durable or in-memory anchor")
	}
	nodes[0].mu.Lock()
	nodes[0].assertion = candidate
	nodes[0].nextAssertion = nil
	nodes[0].mu.Unlock()
	if r := p.Check(context.Background(), c); r.Status != OK {
		t.Fatal("stable next observation could not recover")
	}
}

func TestAgreementCohortAdmissionNeverLearnsAnUnconfiguredManifest(t *testing.T) {
	p, nodes, _, _ := cohortFixture(t)
	c := component(p, "node-agreement")
	if r := p.Check(context.Background(), c); r.Status != OK {
		t.Fatal(r.Detail)
	}
	before := checkpointSnapshot(t, p.agreement.store)
	unknown, _ := cohortAssertion(t, nodes[0].assertion, "unapproved")
	nodes[0].mu.Lock()
	nodes[0].assertion = unknown
	nodes[0].mu.Unlock()
	if r := p.Check(context.Background(), c); r.Status != Down || !strings.Contains(r.Detail, "outside independently accepted cohorts") {
		t.Fatalf("unapproved source cohort was adopted: %s %s", r.Status, r.Detail)
	}
	if checkpointSnapshot(t, p.agreement.store) != before {
		t.Fatal("unapproved cohort changed checkpoint authority")
	}
}

func TestAgreementAcceptedCohortCannotChangePinnedChainConfigurationOrEpoch(t *testing.T) {
	for _, fault := range []string{"chain", "genesis", "rollup", "epoch", "body", "assertion alias", "protocol hold"} {
		t.Run(fault, func(t *testing.T) {
			p, nodes, policy, candidate := cohortFixture(t)
			c := component(p, "node-agreement")
			if r := p.Check(context.Background(), c); r.Status != OK {
				t.Fatal(r.Detail)
			}
			before := checkpointSnapshot(t, p.agreement.store)
			var cfg agreementConfig
			if err := json.Unmarshal(policy, &cfg); err != nil {
				t.Fatal(err)
			}
			var fields map[string]json.RawMessage
			if err := json.Unmarshal(candidate, &fields); err != nil {
				t.Fatal(err)
			}
			var encoded string
			_ = json.Unmarshal(fields["signingMessage"], &encoded)
			message, err := base64.StdEncoding.DecodeString(encoded)
			if err != nil {
				t.Fatal(err)
			}
			changed := message
			switch fault {
			case "chain":
				changed = bytes.Replace(message, []byte(`"l2ChainId":"`+cfg.Expected.ChainID+`"`), []byte(`"l2ChainId":"1"`), 1)
			case "genesis":
				changed = bytes.Replace(message, []byte(cfg.Expected.GenesisHash), []byte("0x"+strings.Repeat("c", 64)), 1)
			case "rollup":
				changed = bytes.Replace(message, []byte(cfg.Expected.RollupSHA256), []byte(strings.Repeat("c", 64)), 1)
			case "epoch":
				var m struct {
					Epoch struct {
						ID string `json:"id"`
					} `json:"epoch"`
				}
				if json.Unmarshal(bytesAfterDomain(message), &m) != nil {
					t.Fatal("epoch fixture")
				}
				changed = bytes.Replace(message, []byte(m.Epoch.ID), []byte(strings.Repeat("c", 64)), 1)
			case "body":
				var original map[string]json.RawMessage
				if json.Unmarshal(nodes[0].assertion, &original) != nil {
					t.Fatal("original fixture")
				}
				fields["signingMessage"] = original["signingMessage"]
				fields["signatures"] = original["signatures"]
			case "assertion alias":
				fields["ManifestSHA256"] = fields["manifestSha256"]
				delete(fields, "manifestSha256")
			case "protocol hold":
				nodes[1].mu.Lock()
				nodes[1].fault = "protocol-hold"
				nodes[1].mu.Unlock()
			}
			var bad json.RawMessage
			if fault == "chain" || fault == "genesis" || fault == "rollup" || fault == "epoch" {
				if bytes.Equal(message, changed) {
					t.Fatal("negative cohort mutation failed")
				}
				var pin string
				bad, pin = signCohortAssertion(t, fields, changed)
				cfg.Releases[1].ManifestSHA256 = pin
			} else {
				bad, err = json.Marshal(fields)
				if err != nil {
					t.Fatal(err)
				}
			}
			raw, err := json.Marshal(cfg)
			if err != nil {
				t.Fatal(err)
			}
			fresh := checkpointProber(t, raw, p.agreement.store, false)
			nodes[1].mu.Lock()
			nodes[1].assertion = bad
			nodes[1].mu.Unlock()
			if r := fresh.Check(context.Background(), component(fresh, "node-agreement")); r.Status != Down || strings.Contains(r.Detail, nodes[1].server.URL) {
				t.Fatalf("incompatible accepted cohort passed: %s %s", r.Status, r.Detail)
			}
			if checkpointSnapshot(t, p.agreement.store) != before || fresh.agreement.last.Number != "" {
				t.Fatal("incompatible accepted cohort advanced or adopted an anchor")
			}
		})
	}
}

func TestAgreementCohortPolicyRestartAndRetirementRetainEpochAgeAndHistory(t *testing.T) {
	p, nodes, policy, candidate := cohortFixture(t)
	c := component(p, "node-agreement")
	if r := p.Check(context.Background(), c); r.Status != OK {
		t.Fatal(r.Detail)
	}
	file := filepath.Join(t.TempDir(), "cohorts.db")
	store := checkpointStore(t, file)
	first := checkpointProber(t, policy, store, true)
	if r := first.Check(context.Background(), component(first, "node-agreement")); r.Status != OK {
		t.Fatal(r.Detail)
	}
	if _, err := store.db.Exec(`UPDATE agreement_checkpoints SET progressed_at=?`, time.Now().Add(-4*time.Minute).Unix()); err != nil {
		t.Fatal(err)
	}
	before := *checkpointSaved(t, first)
	if err := store.db.Close(); err != nil {
		t.Fatal(err)
	}
	var cfg agreementConfig
	if err := json.Unmarshal(policy, &cfg); err != nil {
		t.Fatal(err)
	}
	cfg.Releases = cfg.Releases[1:]
	retired, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	reopened := checkpointStore(t, file)
	fresh := checkpointProber(t, retired, reopened, false)
	if r := fresh.Check(context.Background(), component(fresh, "node-agreement")); r.Status != Down {
		t.Fatal("retired cohort was silently accepted")
	}
	if *checkpointSaved(t, fresh) != before {
		t.Fatal("retiring a cohort forgot the prior epoch checkpoint")
	}
	nodes[0].mu.Lock()
	nodes[0].assertion = candidate
	nodes[0].mu.Unlock()
	r := fresh.Check(context.Background(), component(fresh, "node-agreement"))
	if r.Status != Degraded || !strings.HasPrefix(r.Detail, stalled) || !strings.Contains(r.Detail, "candidate=2") || *checkpointSaved(t, fresh) != before {
		t.Fatal("accepted upgrade reset the retained stale-progress age")
	}
	if agreementNamespaceFor(p.agreement.config.Expected) != agreementNamespaceFor(fresh.agreement.config.Expected) {
		t.Fatal("policy schema or cohort retirement changed epoch scope")
	}
}

func TestAgreementLegacyPolicyUpgradeToCohortsDoesNotBootstrapMissingHistory(t *testing.T) {
	legacy, nodes, raw := agreementProber(t, 12, 10)
	if r := legacy.Check(context.Background(), component(legacy, "node-agreement")); r.Status != OK {
		t.Fatal(r.Detail)
	}
	before := *checkpointSaved(t, legacy)
	candidate, pin := cohortAssertion(t, nodes[0].assertion, "candidate")
	policy := cohortPolicy(t, raw, pin)
	nodes[1].mu.Lock()
	nodes[1].assertion = candidate
	nodes[1].mu.Unlock()
	p := checkpointProber(t, policy, legacy.agreement.store, false)
	if r := p.Check(context.Background(), component(p, "node-agreement")); r.Status != OK || *checkpointSaved(t, p) != before {
		t.Fatal("schema upgrade replaced the retained history")
	}
	empty := checkpointProber(t, policy, checkpointStore(t, filepath.Join(t.TempDir(), "missing.db")), false)
	reads := checkpointNodeReads(nodes)
	if r := empty.Check(context.Background(), component(empty, "node-agreement")); r.Status != Down || checkpointNodeReads(nodes) != reads {
		t.Fatal("new cohort policy bypassed missing-checkpoint refusal")
	}
}

func TestAgreementCohortPolicyRejectsAmbiguousMissingDuplicateOrUnboundedAuthority(t *testing.T) {
	_, _, policy, _ := cohortFixture(t)
	cases := map[string]func(map[string]any){
		"no releases":      func(m map[string]any) { m["releases"] = []any{} },
		"null releases":    func(m map[string]any) { m["releases"] = nil },
		"missing releases": func(m map[string]any) { delete(m, "releases") },
		"too many":         func(m map[string]any) { m["releases"] = make([]any, maxAgreementReleases+1) },
		"duplicate alias": func(m map[string]any) {
			r := m["releases"].([]any)
			r[1].(map[string]any)["id"] = r[0].(map[string]any)["id"]
		},
		"duplicate pin": func(m map[string]any) {
			r := m["releases"].([]any)
			r[1].(map[string]any)["manifestSha256"] = r[0].(map[string]any)["manifestSha256"]
		},
		"zero pin": func(m map[string]any) {
			m["releases"].([]any)[0].(map[string]any)["manifestSha256"] = strings.Repeat("0", 64)
		},
		"missing pin":   func(m map[string]any) { delete(m["releases"].([]any)[0].(map[string]any), "manifestSha256") },
		"unknown field": func(m map[string]any) { m["releases"].([]any)[0].(map[string]any)["future"] = true },
		"release alias": func(m map[string]any) {
			r := m["releases"].([]any)[0].(map[string]any)
			r["ID"] = r["id"]
			delete(r, "id")
		},
		"root alias":                         func(m map[string]any) { m["Releases"] = m["releases"]; delete(m, "releases") },
		"mixed schema":                       func(m map[string]any) { m["expected"].(map[string]any)["manifestSha256"] = strings.Repeat("1", 64) },
		"legacy schema":                      func(m map[string]any) { m["schema"] = 1 },
		"schema 3 needs a loaded rollup pin": func(m map[string]any) { m["schema"] = 3 },
		"schema 3 refuses an invalid loaded rollup pin": func(m map[string]any) {
			m["schema"] = 3
			m["expected"].(map[string]any)["loadedRollupSha256"] = strings.Repeat("0", 64)
		},
		"schema 2 refuses an undeclared field": func(m map[string]any) {
			m["expected"].(map[string]any)["loadedRollupSha256"] = strings.Repeat("a", 64)
		},
		"future schema": func(m map[string]any) { m["schema"] = 4 },
		"private alias": func(m map[string]any) {
			m["releases"].([]any)[0].(map[string]any)["id"] = "https://private.invalid/path"
		},
	}
	for name, change := range cases {
		t.Run(name, func(t *testing.T) {
			var fields map[string]any
			if json.Unmarshal(policy, &fields) != nil {
				t.Fatal("invalid fixture")
			}
			change(fields)
			raw, _ := json.Marshal(fields)
			p := NewProber("https://unused.invalid", "", "", "", "", time.Second)
			if err := p.WithAgreement(raw); err == nil || p.agreement != nil {
				t.Fatal("invalid cohort authority was accepted")
			}
		})
	}
}

func TestAgreementCohortBoundsLoadWithoutContactingOrLearningFromNodes(t *testing.T) {
	_, nodes, policy, _ := cohortFixture(t)
	var cfg agreementConfig
	if err := json.Unmarshal(policy, &cfg); err != nil {
		t.Fatal(err)
	}
	for len(cfg.Releases) < maxAgreementReleases {
		n := len(cfg.Releases)
		hash := sha256.Sum256([]byte("public accepted cohort fixture " + string(rune('a'+n))))
		cfg.Releases = append(cfg.Releases, agreementRelease{ID: "cohort-" + string(rune('a'+n)), ManifestSHA256: hex.EncodeToString(hash[:])})
	}
	raw, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	p := NewProber("https://unused.invalid", "", "", "", "", time.Second)
	reads := checkpointNodeReads(nodes)
	if err := p.WithAgreement(raw); err != nil {
		t.Fatal(err)
	}
	defer p.agreement.client.CloseIdleConnections()
	if len(p.agreement.acceptedReleases) != maxAgreementReleases || checkpointNodeReads(nodes) != reads {
		t.Fatal("cohort policy learned authority through endpoint reads")
	}
	// Decoded policy owns its bytes; later caller changes cannot add authority.
	for i := range raw {
		raw[i] = ' '
	}
	if len(p.agreement.acceptedReleases) != maxAgreementReleases {
		t.Fatal("caller buffer altered accepted cohort authority")
	}
}

func TestAgreementMixedCohortsCannotHideADivergentMinorityNode(t *testing.T) {
	original, nodes, legacy := agreementProber(t, 12, 10, 10)
	candidate, pin := cohortAssertion(t, nodes[0].assertion, "candidate")
	policy := cohortPolicy(t, legacy, pin)
	p := checkpointProber(t, policy, original.agreement.store, true)
	nodes[2].mu.Lock()
	nodes[2].assertion = candidate
	nodes[2].fork = true
	nodes[2].mu.Unlock()
	if r := p.Check(context.Background(), component(p, "node-agreement")); r.Status != Down {
		t.Fatal("mixed cohort majority concealed another configured node's divergence")
	}
	if checkpointSnapshot(t, p.agreement.store) != "null" || p.agreement.last.Number != "" {
		t.Fatal("divergent cohort bootstrap created an agreement anchor")
	}
}

func TestAgreementCohortBootstrapCommandUsesActualSchemaTwoPolicy(t *testing.T) {
	_, _, raw, _ := cohortFixture(t)
	dir := t.TempDir()
	policy := filepath.Join(dir, "policy.json")
	database := filepath.Join(dir, "cohorts.db")
	if err := os.WriteFile(policy, raw, 0600); err != nil {
		t.Fatal(err)
	}
	cmd, cancel := checkpointChild(t, "bootstrap-command", policy, database)
	output, err := cmd.CombinedOutput()
	cancel()
	if err != nil || !strings.Contains(string(output), "Agreement checkpoint initialized.") || !strings.Contains(string(output), "candidate=1, predecessor=1") {
		t.Fatalf("owned cohort bootstrap failed: %s", output)
	}
	store := checkpointStore(t, database)
	before := checkpointSnapshot(t, store)
	if before == "null" {
		t.Fatal("cohort bootstrap did not retain a checkpoint")
	}
	store.db.Close()
	cmd, cancel = checkpointChild(t, "bootstrap-command", policy, database)
	_, err = cmd.CombinedOutput()
	cancel()
	if err == nil {
		t.Fatal("cohort bootstrap replaced existing scope")
	}
	reopened := checkpointStore(t, database)
	if checkpointSnapshot(t, reopened) != before {
		t.Fatal("repeated cohort bootstrap modified original evidence")
	}
}
