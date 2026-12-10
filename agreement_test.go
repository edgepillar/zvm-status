package main

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// A deterministic public Go release vector, with no private key material.
// The independent status implementation must agree with its manifest/epoch pins.
func agreementVector(t *testing.T) (agreementExpected, json.RawMessage) {
	t.Helper()
	raw, err := os.ReadFile("testdata/release-assertion.json")
	if err != nil {
		t.Fatal(err)
	}
	var vector struct{ Assertion json.RawMessage }
	if err := json.Unmarshal(raw, &vector); err != nil {
		t.Fatal(err)
	}
	var assertion struct{ SigningMessage, ManifestSHA256, EpochSHA256 string }
	if err := json.Unmarshal(vector.Assertion, &assertion); err != nil {
		t.Fatal(err)
	}
	message, err := base64.StdEncoding.DecodeString(assertion.SigningMessage)
	if err != nil {
		t.Fatal(err)
	}
	var manifest struct {
		Epoch struct{ L2ChainID, L2GenesisHash, RollupSHA256 string }
	}
	if err := json.Unmarshal(bytesAfterDomain(message), &manifest); err != nil {
		t.Fatal(err)
	}
	e := agreementExpected{
		ChainID: manifest.Epoch.L2ChainID, GenesisHash: manifest.Epoch.L2GenesisHash,
		RollupSHA256: manifest.Epoch.RollupSHA256, ManifestSHA256: assertion.ManifestSHA256,
		EpochSHA256: assertion.EpochSHA256,
	}
	return e, vector.Assertion
}

func bytesAfterDomain(raw []byte) []byte { return raw[len("ZVM release manifest v1\n"):] }

type agreementFixture struct {
	mu            sync.Mutex
	server        *httptest.Server
	expected      agreementExpected
	info          json.RawMessage
	nextInfo      json.RawMessage
	assertion     json.RawMessage
	nextAssertion json.RawMessage
	loadedEpoch   json.RawMessage
	nextEpoch     json.RawMessage
	head          uint64
	fault         string
	fork          bool
	tags          map[string]int
	releases      int
	epochs        int
	infos         int
	finals        int
}

func agreementBlockHash(n uint64, fork bool) string {
	h := sha256.Sum256([]byte(fmt.Sprintf("public-synthetic-block-%d-%t", n, fork)))
	return "0x" + hex.EncodeToString(h[:])
}

func agreementServer(t *testing.T, e agreementExpected, assertion json.RawMessage, head uint64) *agreementFixture {
	t.Helper()
	f := &agreementFixture{expected: e, assertion: assertion, head: head, tags: map[string]int{}}
	f.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if f.fault == "oversized" {
			w.Write([]byte(strings.Repeat(" ", agreementLimit+1)))
			return
		}
		if f.fault == "duplicate" {
			w.Write([]byte(`{"l2":{},"l2":{}}`))
			return
		}
		if f.fault == "trailing" {
			w.Write([]byte(`{} {}`))
			return
		}
		if f.fault == "unavailable" {
			w.WriteHeader(503)
			return
		}
		if r.URL.Path == "/api/info" {
			f.infos++
			if len(f.nextInfo) != 0 && f.infos > 1 {
				w.Write(f.nextInfo)
				return
			}
			if len(f.info) != 0 {
				w.Write(f.info)
				return
			}
			var chain any = json.Number(e.ChainID)
			genesis := e.GenesisHash
			if f.fault == "info-chain" {
				chain = "1"
			}
			if f.fault == "info-genesis" {
				genesis = ""
			}
			if f.fault == "info-chain-string" {
				chain = e.ChainID
			}
			info := map[string]any{"l2": map[string]any{"chainId": chain, "genesisHash": genesis}}
			switch f.fault {
			case "protocol-hold":
				info["protocol"] = map[string]any{"enforced": true, "blocked": true, "reason": "untrusted-private-diagnostic"}
			case "protocol-late-hold":
				info["protocol"] = map[string]any{"enforced": true, "blocked": f.releases > 0}
			case "protocol-null":
				info["protocol"] = nil
			case "protocol-malformed":
				info["protocol"] = "untrusted-private-diagnostic"
			case "protocol-alias":
				info["Protocol"] = map[string]any{"enforced": true, "blocked": false}
			}
			json.NewEncoder(w).Encode(info)
			return
		}
		if r.URL.Path == "/api/release" {
			f.releases++
			if f.fault == "release" || (f.fault == "release-changes" && f.releases > 1) {
				w.Write([]byte(`{"schema":1,"manifestSha256":"untrusted-private-diagnostic"}`))
				return
			}
			if f.nextAssertion != nil && f.releases > 1 {
				w.Write(f.nextAssertion)
				return
			}
			w.Write(f.assertion)
			return
		}
		if r.URL.Path == "/api/epoch" {
			f.epochs++
			response := f.loadedEpoch
			if f.nextEpoch != nil && f.epochs > 1 {
				response = f.nextEpoch
			}
			if len(response) == 0 {
				http.NotFound(w, r)
				return
			}
			w.Write(response)
			return
		}
		if r.URL.Path != "/rpc" || r.Method != http.MethodPost {
			http.NotFound(w, r)
			return
		}
		var request struct {
			Method string
			Params []json.RawMessage
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Error(err)
			return
		}
		var result any
		switch request.Method {
		case "eth_chainId":
			chain, _ := strconv.ParseUint(e.ChainID, 10, 64)
			result = fmt.Sprintf("0x%x", chain)
			if f.fault == "rpc-chain" {
				result = "0x1"
			}
		case "eth_getBlockByNumber":
			var tag string
			if len(request.Params) != 2 || string(request.Params[1]) != "false" || json.Unmarshal(request.Params[0], &tag) != nil {
				t.Error("not an exact header request")
				return
			}
			f.tags[tag]++
			n := f.head
			if tag == "finalized" {
				f.finals++
				if f.fault == "finality-regresses" && f.finals > 1 {
					n--
				}
				if f.fault == "finality-advances" && f.finals > 1 {
					n++
				}
			} else {
				var err error
				n, err = agreementQuantity(tag)
				if err != nil {
					t.Error("unexpected block tag", tag)
					return
				}
			}
			hash := agreementBlockHash(n, f.fork)
			if n == 0 {
				hash = e.GenesisHash
			}
			if f.fault == "rpc-genesis" && n == 0 {
				hash = agreementBlockHash(0, false)
			}
			if n > 0 && f.fault == "anchor" && strings.HasPrefix(tag, "0x") {
				hash = agreementBlockHash(n, true)
			}
			if n > 0 && f.fault == "reread" && f.tags[tag] > 1 && strings.HasPrefix(tag, "0x") {
				hash = agreementBlockHash(n, true)
			}
			if n > 0 && f.fault == "late-anchor" && f.tags[tag] > 1 && strings.HasPrefix(tag, "0x") && f.finals > 1 {
				hash = agreementBlockHash(n, true)
			}
			if f.fault == "wrong-number" && n > 0 && strings.HasPrefix(tag, "0x") {
				n++
			}
			if f.fault == "zero-hash" && n > 0 {
				hash = "0x" + strings.Repeat("0", 64)
			}
			if f.fault == "quantity" && n > 0 {
				result = agreementBlock{Number: "0x00a", Hash: hash}
			} else {
				result = agreementBlock{Number: fmt.Sprintf("0x%x", n), Hash: hash}
			}
			if f.fault == "no-finality" && tag == "finalized" {
				result = nil
			}
			if f.fault == "block-case" {
				result = map[string]any{"Number": fmt.Sprintf("0x%x", n), "Hash": hash}
			}
		default:
			t.Error("unexpected RPC method", request.Method)
			return
		}
		id := any(1)
		var rpcErr any
		if f.fault == "wrong-id" {
			id = 2
		}
		if f.fault == "rpc-error" {
			rpcErr = map[string]any{"code": -32000, "message": "untrusted-private-diagnostic"}
		}
		if f.fault == "rpc-case" {
			json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "ID": id, "result": result})
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": id, "result": result, "error": rpcErr})
	}))
	t.Cleanup(f.server.Close)
	return f
}

func agreementProber(t *testing.T, heads ...uint64) (*Prober, []*agreementFixture, []byte) {
	t.Helper()
	e, assertion := agreementVector(t)
	cfg := agreementConfig{Schema: 1, Expected: e}
	var nodes []*agreementFixture
	for i, head := range heads {
		node := agreementServer(t, e, assertion, head)
		nodes = append(nodes, node)
		cfg.Nodes = append(cfg.Nodes, agreementNode{ID: fmt.Sprintf("node-%d", i), URL: node.server.URL})
	}
	raw, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	p := NewProber("https://unused.invalid", "", "", "", "", time.Hour)
	if err := p.WithAgreement(raw); err != nil {
		t.Fatal(err)
	}
	store, err := OpenStore(filepath.Join(t.TempDir(), "status.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.db.Close() })
	if err := p.WithAgreementStore(store, true); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.agreement.client.CloseIdleConnections)
	return p, nodes, raw
}

func TestAgreementUsesACommonFinalizedHeightAndIndependentVector(t *testing.T) {
	p, nodes, _ := agreementProber(t, 12, 10, 11)
	r := p.Check(context.Background(), component(p, "node-agreement"))
	if r.Status != OK || !strings.Contains(r.Detail, "3 nodes agree at finalized block 10") {
		t.Fatalf("%s: %s", r.Status, r.Detail)
	}
	for _, node := range nodes {
		node.mu.Lock()
		reads := node.tags["0xa"]
		latest := node.tags["latest"]
		node.mu.Unlock()
		if reads < 2 || latest != 0 {
			t.Fatal("common canonical header was not rechecked, or latest was used")
		}
	}
}

func TestAgreementRefusesDivergentCommonBlocks(t *testing.T) {
	p, nodes, _ := agreementProber(t, 12, 10)
	nodes[1].fork = true
	r := p.Check(context.Background(), component(p, "node-agreement"))
	if r.Status != Down || !strings.Contains(r.Detail, "nodes disagree at finalized block 10") {
		t.Fatalf("%s: %s", r.Status, r.Detail)
	}
}

func TestAgreementRefusesIncompleteChangedOrUnpinnedObservations(t *testing.T) {
	for _, fault := range []string{"oversized", "duplicate", "trailing", "unavailable", "info-chain", "info-chain-string", "info-genesis", "release", "release-changes", "rpc-chain", "rpc-genesis", "anchor", "late-anchor", "reread", "wrong-number", "zero-hash", "quantity", "no-finality", "wrong-id", "rpc-error", "rpc-case", "block-case", "finality-regresses", "protocol-hold", "protocol-late-hold", "protocol-null", "protocol-malformed", "protocol-alias"} {
		t.Run(fault, func(t *testing.T) {
			p, nodes, _ := agreementProber(t, 12, 10)
			nodes[1].fault = fault
			r := p.Check(context.Background(), component(p, "node-agreement"))
			if r.Status != Down {
				t.Fatalf("%s: %s", r.Status, r.Detail)
			}
			if strings.Contains(r.Detail, nodes[1].server.URL) || strings.Contains(r.Detail, "private-diagnostic") {
				t.Fatal("private endpoint or remote error was exposed")
			}
		})
	}
}

func TestAgreementKeepsThePreviousFinalizedAnchorAcrossRounds(t *testing.T) {
	for _, mode := range []string{"same-height-reorg", "higher-head-reorg", "regression"} {
		t.Run(mode, func(t *testing.T) {
			p, nodes, _ := agreementProber(t, 10, 10)
			c := component(p, "node-agreement")
			if r := p.Check(context.Background(), c); r.Status != OK {
				t.Fatal(r.Detail)
			}
			for _, node := range nodes {
				node.mu.Lock()
				if mode == "regression" {
					node.head--
				} else {
					node.fork = true
					if mode == "higher-head-reorg" {
						node.head++
					}
				}
				node.mu.Unlock()
			}
			if r := p.Check(context.Background(), c); r.Status != Down {
				t.Fatalf("changed finalized history: %s %s", r.Status, r.Detail)
			}
			if p.agreement.last.Number != "0xa" || p.agreement.last.Hash != agreementBlockHash(10, false) {
				t.Fatal("failed round replaced the accepted anchor")
			}
		})
	}
}

func TestAgreementMarksAStalledCommonHeightDegraded(t *testing.T) {
	p, _, _ := agreementProber(t, 10, 10)
	c := component(p, "node-agreement")
	if r := p.Check(context.Background(), c); r.Status != OK {
		t.Fatal(r.Detail)
	}
	if _, err := p.agreement.store.db.Exec(`UPDATE agreement_checkpoints SET progressed_at=?`, time.Now().Add(-4*time.Minute).Unix()); err != nil {
		t.Fatal(err)
	}
	if r := p.Check(context.Background(), c); r.Status != Degraded || !strings.HasPrefix(r.Detail, stalled) {
		t.Fatalf("%s: %s", r.Status, r.Detail)
	}
}

func TestAgreementCannotCallGenesisAgreementHealthy(t *testing.T) {
	p, _, _ := agreementProber(t, 0, 0)
	if r := p.Check(context.Background(), component(p, "node-agreement")); r.Status != Down {
		t.Fatal("genesis-only observations passed")
	}
}

func TestAgreementPolicyIsStrictAndNeverLearnsPinsFromNodes(t *testing.T) {
	_, _, original := agreementProber(t, 10, 10)
	cases := map[string]func(map[string]any){
		"one node":             func(m map[string]any) { m["nodes"] = m["nodes"].([]any)[:1] },
		"too many nodes":       func(m map[string]any) { m["nodes"] = make([]any, 9) },
		"unknown policy field": func(m map[string]any) { m["future"] = true },
		"unknown node field":   func(m map[string]any) { m["nodes"].([]any)[0].(map[string]any)["future"] = true },
		"duplicate alias":      func(m map[string]any) { m["nodes"].([]any)[1].(map[string]any)["id"] = "node-0" },
		"duplicate URL": func(m map[string]any) {
			m["nodes"].([]any)[1].(map[string]any)["url"] = m["nodes"].([]any)[0].(map[string]any)["url"]
		},
		"credentials": func(m map[string]any) {
			m["nodes"].([]any)[0].(map[string]any)["url"] = "https://private:secret@node.invalid"
		},
		"query": func(m map[string]any) {
			m["nodes"].([]any)[0].(map[string]any)["url"] = "https://node.invalid?secret=hidden"
		},
		"scheme":         func(m map[string]any) { m["nodes"].([]any)[0].(map[string]any)["url"] = "file:///private/path" },
		"missing pin":    func(m map[string]any) { delete(m["expected"].(map[string]any), "rollupSha256") },
		"unsafe decimal": func(m map[string]any) { m["expected"].(map[string]any)["chainId"] = "01" },
		"zero digest":    func(m map[string]any) { m["expected"].(map[string]any)["epochSha256"] = strings.Repeat("0", 64) },
		"case alias":     func(m map[string]any) { m["Schema"] = m["schema"]; delete(m, "schema") },
		"nested case alias": func(m map[string]any) {
			v := m["expected"].(map[string]any)
			v["ChainID"] = v["chainId"]
			delete(v, "chainId")
		},
		"node case alias": func(m map[string]any) {
			v := m["nodes"].([]any)[0].(map[string]any)
			v["URL"] = v["url"]
			delete(v, "url")
		},
		"duplicate default port": func(m map[string]any) {
			v := m["nodes"].([]any)
			v[0].(map[string]any)["url"] = "https://node.invalid/zvm"
			v[1].(map[string]any)["url"] = "https://NODE.invalid:443/zvm/"
		},
		"empty query": func(m map[string]any) { m["nodes"].([]any)[0].(map[string]any)["url"] = "https://node.invalid?" },
		"path normalization": func(m map[string]any) {
			m["nodes"].([]any)[0].(map[string]any)["url"] = "https://node.invalid/zvm/../other"
		},
	}
	for name, change := range cases {
		t.Run(name, func(t *testing.T) {
			var body map[string]any
			json.Unmarshal(original, &body)
			change(body)
			raw, _ := json.Marshal(body)
			p := NewProber("https://unused.invalid", "", "", "", "", time.Hour)
			if err := p.WithAgreement(raw); err == nil || p.agreement != nil {
				t.Fatal("invalid policy was accepted")
			}
		})
	}
	for _, raw := range [][]byte{append(append([]byte{}, original...), []byte(` {}`)...), []byte(strings.Replace(string(original), `"schema":1`, `"schema":1,"schema":1`, 1)), []byte(strings.Replace(string(original), `"schema":1`, `"schema":1,"\u0073chema":1`, 1))} {
		p := NewProber("https://unused.invalid", "", "", "", "", time.Hour)
		if p.WithAgreement(raw) == nil {
			t.Fatal("ambiguous policy accepted")
		}
	}
}

func TestAgreementRequestsRespectCancellationAndDoNotFollowRedirects(t *testing.T) {
	t.Run("deadline", func(t *testing.T) {
		p, nodes, _ := agreementProber(t, 10, 10)
		blocked := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { <-r.Context().Done() }))
		defer blocked.Close()
		p.agreement.config.Nodes[0].URL = blocked.URL
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
		defer cancel()
		if r := p.Check(ctx, component(p, "node-agreement")); r.Status != Down {
			t.Fatal("canceled agreement passed")
		}
		_ = nodes
	})
	t.Run("redirect", func(t *testing.T) {
		p, _, _ := agreementProber(t, 10, 10)
		var followed atomic.Int64
		target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { followed.Add(1) }))
		defer target.Close()
		redirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, target.URL, 302) }))
		defer redirect.Close()
		p.agreement.config.Nodes[0].URL = redirect.URL
		if r := p.Check(context.Background(), component(p, "node-agreement")); r.Status != Down || followed.Load() != 0 {
			t.Fatal("redirect followed or accepted")
		}
	})
}

func TestAgreementIsOptIn(t *testing.T) {
	p := NewProber("https://unused.invalid", "", "", "", "", time.Hour)
	if component(p, "node-agreement") != nil {
		t.Fatal("unconfigured agreement claims coverage")
	}
}

func TestAgreementPolicyFileLimitsAndFrozenConfiguration(t *testing.T) {
	p, _, raw := agreementProber(t, 10, 10)
	if p.WithAgreement(raw) == nil {
		t.Fatal("configured policy could be replaced without a restart")
	}
	file := filepath.Join(t.TempDir(), "agreement.json")
	if err := os.WriteFile(file, raw, 0600); err != nil {
		t.Fatal(err)
	}
	got, err := readAgreementConfig(file)
	if err != nil || string(got) != string(raw) {
		t.Fatal("regular bounded policy did not load")
	}
	if err := os.WriteFile(file, make([]byte, (64<<10)+1), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := readAgreementConfig(file); err == nil {
		t.Fatal("oversized policy was accepted")
	}
	if _, err := readAgreementConfig(file + "-missing"); err == nil || strings.Contains(err.Error(), file) {
		t.Fatal("missing file accepted or path exposed")
	}
}

func TestAgreementJSONRejectsInvalidUTF8AndExcessiveNesting(t *testing.T) {
	for _, raw := range [][]byte{[]byte("{\"x\":\"\xff\"}"), []byte(strings.Repeat("[", 34) + "0" + strings.Repeat("]", 34))} {
		var value any
		if agreementJSON(raw, &value, false) == nil {
			t.Fatal("invalid bounded JSON accepted")
		}
	}
}

func TestAgreementExampleUsesOnlyThePublicFixturePins(t *testing.T) {
	raw, err := os.ReadFile("agreement.example.json")
	if err != nil {
		t.Fatal(err)
	}
	p := NewProber("https://unused.invalid", "", "", "", "", time.Hour)
	if err := p.WithAgreement(raw); err != nil {
		t.Fatal(err)
	}
	defer p.agreement.client.CloseIdleConnections()
	expected, _ := agreementVector(t)
	if p.agreement.config.Expected != expected {
		t.Fatal("example no longer uses the synthetic fixture pins")
	}
	for _, node := range p.agreement.config.Nodes {
		if !strings.Contains(node.URL, ".invalid") {
			t.Fatal("example names a real node")
		}
	}
}

func TestAgreementPreservesFullUint64BlockHeights(t *testing.T) {
	for _, height := range []uint64{9007199254740993, ^uint64(0) - 1} {
		t.Run(strconv.FormatUint(height, 10), func(t *testing.T) {
			p, _, _ := agreementProber(t, height+1, height)
			r := p.Check(context.Background(), component(p, "node-agreement"))
			if r.Status != OK || p.agreement.last.Number != fmt.Sprintf("0x%x", height) {
				t.Fatalf("height lost precision: %s %s", r.Status, r.Detail)
			}
		})
	}
}

func TestAgreementAllowsProgressWhilePreservingTheOriginalAnchor(t *testing.T) {
	for _, mode := range []string{"between-rounds", "during-round"} {
		t.Run(mode, func(t *testing.T) {
			p, nodes, _ := agreementProber(t, 12, 10)
			c := component(p, "node-agreement")
			if r := p.Check(context.Background(), c); r.Status != OK {
				t.Fatal(r.Detail)
			}
			for _, node := range nodes {
				node.mu.Lock()
				if mode == "between-rounds" {
					node.head++
				} else {
					node.fault = "finality-advances"
				}
				node.mu.Unlock()
			}
			if r := p.Check(context.Background(), c); r.Status != OK {
				t.Fatalf("ordinary progress refused: %s %s", r.Status, r.Detail)
			}
		})
	}
}
