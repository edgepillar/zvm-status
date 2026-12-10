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
	legacy, nodes, config := pinnedNodeWire(t, "ZVM_TEST_STATUS_AGREEMENT_IMPORT")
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

func pinnedNodeWire(t *testing.T, variable string) (*Prober, []*agreementFixture, agreementConfig) {
	t.Helper()
	path := os.Getenv(variable)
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
	var declaration struct {
		ManifestSHA256 string `json:"manifestSha256"`
	}
	if json.Unmarshal(fixture.Responses["/api/release"], &declaration) != nil || !agreementDigest(declaration.ManifestSHA256) {
		t.Fatal("invalid manifest pin in the owned producer fixture")
	}

	legacy, nodes, policy := agreementProber(t, 12, 10)
	var config agreementConfig
	if err := json.Unmarshal(policy, &config); err != nil {
		t.Fatal(err)
	}
	if variable == "ZVM_TEST_STATUS_AGREEMENT_IMPORT" && declaration.ManifestSHA256 != config.Expected.ManifestSHA256 {
		t.Fatal("legacy producer fixture disagrees with the independent release vector")
	}
	config.Schema = agreementLoadedRollupSchema
	config.Releases = []agreementRelease{{ID: "reviewed", ManifestSHA256: declaration.ManifestSHA256}}
	config.Expected.ManifestSHA256 = ""
	config.Expected.LoadedRollupSHA256 = fixture.ExpectedLoadedRollupHash
	for _, node := range nodes {
		node.mu.Lock()
		node.info = fixture.Responses["/api/info"]
		node.assertion = fixture.Responses["/api/release"]
		node.loadedEpoch = fixture.Responses["/api/epoch"]
		node.mu.Unlock()
	}
	return legacy, nodes, config
}

func TestAgreementConsumesPinnedNodeProtocolPolicy(t *testing.T) {
	legacy, nodes, config := pinnedNodeWire(t, "ZVM_TEST_STATUS_PROTOCOL_IMPORT")
	wire, err := json.Marshal(config)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	probe := checkpointProber(t, wire, legacy.agreement.store, true)
	check := component(probe, "node-agreement")
	if r := probe.Check(ctx, check); r.Status != OK {
		t.Fatalf("enforced Node observations did not establish agreement: %s", r.Detail)
	}
	before := *checkpointSaved(t, probe)
	for _, node := range nodes {
		node.mu.Lock()
		node.head++
		node.mu.Unlock()
	}

	changed := nodes[0]
	changed.mu.Lock()
	good := changed.info
	changed.mu.Unlock()
	for _, spec := range []struct {
		name string
		edit func(map[string]json.RawMessage, map[string]json.RawMessage)
		late bool
	}{
		{"missing protocol observation", func(info, _ map[string]json.RawMessage) { delete(info, "protocol") }, false},
		{"enforcement disabled", func(_, fields map[string]json.RawMessage) { fields["enforced"] = json.RawMessage("false") }, false},
		{"unobserved policy fingerprint", func(_, fields map[string]json.RawMessage) { delete(fields, "policySha256") }, false},
		{"policy changes during the recheck", func(_, fields map[string]json.RawMessage) {
			raw, _ := json.Marshal(fmt.Sprintf("%x", sha256.Sum256([]byte("different fixture protocol policy"))))
			fields["policySha256"] = raw
		}, true},
	} {
		t.Run(spec.name, func(t *testing.T) {
			var info, protocol map[string]json.RawMessage
			if json.Unmarshal(good, &info) != nil || json.Unmarshal(info["protocol"], &protocol) != nil || protocol == nil {
				t.Fatal("the producer fixture has no protocol observation")
			}
			spec.edit(info, protocol)
			if _, keep := info["protocol"]; keep {
				encoded, err := json.Marshal(protocol)
				if err != nil {
					t.Fatal(err)
				}
				info["protocol"] = encoded
			}
			altered, err := json.Marshal(info)
			if err != nil {
				t.Fatal(err)
			}
			changed.mu.Lock()
			changed.infos = 0
			if spec.late {
				changed.nextInfo = altered
			} else {
				changed.info = altered
			}
			changed.mu.Unlock()
			defer func() {
				changed.mu.Lock()
				changed.info, changed.nextInfo = good, nil
				changed.mu.Unlock()
			}()
			r := probe.Check(ctx, check)
			if r.Status != Down || !strings.Contains(r.Detail, "pinned release policy") || *checkpointSaved(t, probe) != before || probe.agreement.last != before.Block {
				t.Fatalf("the policy observation did not preserve both agreement anchors: %s", r.Detail)
			}
			changed.mu.Lock()
			reads := changed.infos
			changed.mu.Unlock()
			if spec.late && reads != 2 {
				t.Fatal("the recheck did not observe both protocol replies")
			}
		})
	}

	if r := probe.Check(ctx, check); r.Status != OK {
		t.Fatalf("matching enforced policies did not recover: %s", r.Detail)
	}
	if after := checkpointSaved(t, probe); after.Block.Number != "0xb" || after.Revision != before.Revision+1 {
		t.Fatal("the consistent next observation did not advance the original checkpoint")
	}
}
