package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
	"testing"
)

func TestAgreementConsumesPinnedNodeWire(t *testing.T) {
	path := os.Getenv("ZVM_TEST_STATUS_AGREEMENT_IMPORT")
	if path == "" {
		t.Skip("requires observations exported by the pinned Node fixture")
	}
	input, err := os.Open(path)
	if err != nil {
		t.Fatal("cannot open the Node observation fixture")
	}
	t.Cleanup(func() { _ = input.Close() })
	const fixtureLimit = 64 << 10
	raw, err := io.ReadAll(io.LimitReader(input, fixtureLimit+1))
	var fixture struct {
		Schema                   int               `json:"schema"`
		ExpectedLoadedRollupHash string            `json:"expectedLoadedRollupSha256"`
		Responses                map[string][]byte `json:"responses"`
	}
	if err != nil || len(raw) > fixtureLimit || agreementJSON(raw, &fixture, true) != nil || fixture.Schema != 1 ||
		!agreementDigest(fixture.ExpectedLoadedRollupHash) || len(fixture.Responses) != 3 {
		t.Fatal("invalid Node observation fixture")
	}
	for _, path := range []string{"/api/info", "/api/release", "/api/epoch"} {
		if !json.Valid(fixture.Responses[path]) {
			t.Fatalf("missing or invalid response for %s", path)
		}
	}

	legacy, nodes, policy := agreementProber(t, 12, 10)
	var config agreementConfig
	if err := json.Unmarshal(policy, &config); err != nil {
		t.Fatal(err)
	}
	config.Schema = agreementLoadedRollupSchema
	config.Releases = []agreementRelease{{ID: "reviewed", ManifestSHA256: config.Expected.ManifestSHA256}}
	config.Expected.ManifestSHA256 = ""
	config.Expected.LoadedRollupSHA256 = fixture.ExpectedLoadedRollupHash
	for _, node := range nodes {
		node.mu.Lock()
		node.info = fixture.Responses["/api/info"]
		node.assertion = fixture.Responses["/api/release"]
		node.loadedEpoch = fixture.Responses["/api/epoch"]
		node.mu.Unlock()
	}

	build := func(cfg agreementConfig, initialize bool) *Prober {
		t.Helper()
		wire, err := json.Marshal(cfg)
		if err != nil {
			t.Fatal(err)
		}
		return checkpointProber(t, wire, legacy.agreement.store, initialize)
	}
	ctx := context.Background()
	probe := build(config, true)
	check := component(probe, "node-agreement")
	r := probe.Check(ctx, check)
	if r.Status != OK || !strings.Contains(r.Detail, "agree at finalized block 10") ||
		!strings.Contains(r.Detail, "loaded rollup fingerprint matches") || !strings.Contains(r.Detail, "reviewed=2") {
		t.Fatalf("pinned Node responses did not establish agreement: %s", r.Detail)
	}
	before := *checkpointSaved(t, probe)
	if before.Block.Number != "0xa" || before.Block.Hash != agreementBlockHash(10, false) {
		t.Fatal("the common finalized block did not become the durable checkpoint")
	}
	for _, node := range nodes {
		node.mu.Lock()
		reads := node.epochs
		node.head++
		node.mu.Unlock()
		if reads != 2 {
			t.Fatalf("expected two verified epoch reads per node, got %d", reads)
		}
	}

	other := config
	other.Expected.LoadedRollupSHA256 = fmt.Sprintf("%x", sha256.Sum256([]byte("different independently pinned fixture configuration")))
	refusing := build(other, false)
	r = refusing.Check(ctx, component(refusing, "node-agreement"))
	if r.Status != Down || !strings.Contains(r.Detail, "loaded rollup observation") || *checkpointSaved(t, probe) != before {
		t.Fatalf("a different configuration pin did not hold the checkpoint: %s", r.Detail)
	}

	if r := probe.Check(ctx, check); r.Status != OK {
		t.Fatalf("the verified Node observations did not advance: %s", r.Detail)
	}
	if after := checkpointSaved(t, probe); after.Block.Number != "0xb" || after.Revision != before.Revision+1 {
		t.Fatal("the consistent next observation did not advance the original checkpoint")
	}
}
