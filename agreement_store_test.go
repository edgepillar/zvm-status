package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func checkpointStore(t *testing.T, file string) *Store {
	t.Helper()
	s, err := OpenStore(file)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.db.Close() })
	return s
}

func checkpointProber(t *testing.T, raw []byte, store *Store, initialize bool) *Prober {
	t.Helper()
	p := NewProber("https://unused.invalid", "", "", "", "", time.Hour)
	if err := p.WithAgreement(raw); err != nil {
		t.Fatal(err)
	}
	if err := p.WithAgreementStore(store, initialize); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.agreement.client.CloseIdleConnections)
	return p
}

func checkpointSaved(t *testing.T, p *Prober) *agreementCheckpoint {
	t.Helper()
	c, err := p.agreement.store.agreementCheckpoint(context.Background(), agreementNamespaceFor(p.agreement.config.Expected))
	if err != nil || c == nil {
		t.Fatalf("checkpoint unavailable: %v", err)
	}
	return c
}

func checkpointSnapshot(t *testing.T, s *Store) string {
	t.Helper()
	rows, err := s.db.Query(`SELECT scope,schema,chain_id,genesis_hash,epoch_sha256,block_number,block_hash,progressed_at,revision FROM agreement_checkpoints ORDER BY scope`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var all [][]any
	for rows.Next() {
		row := make([]any, 9)
		dest := make([]any, 9)
		for i := range row {
			dest[i] = &row[i]
		}
		if err := rows.Scan(dest...); err != nil {
			t.Fatal(err)
		}
		all = append(all, row)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(all)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func checkpointNodeReads(nodes []*agreementFixture) int {
	total := 0
	for _, node := range nodes {
		node.mu.Lock()
		total += node.releases
		node.mu.Unlock()
	}
	return total
}

func TestAgreementMissingCheckpointCannotBootstrapDuringNormalChecks(t *testing.T) {
	_, nodes, raw := agreementProber(t, 12, 10)
	s := checkpointStore(t, filepath.Join(t.TempDir(), "status.db"))
	p := checkpointProber(t, raw, s, false)
	before := checkpointNodeReads(nodes)
	for i := 0; i < 2; i++ {
		r := p.Check(context.Background(), component(p, "node-agreement"))
		if r.Status != Down || !strings.Contains(r.Detail, "checkpoint is missing") {
			t.Fatalf("%s: %s", r.Status, r.Detail)
		}
	}
	if checkpointNodeReads(nodes) != before || checkpointSnapshot(t, s) != "null" {
		t.Fatal("normal missing-checkpoint checks queried nodes or wrote a new record")
	}
}

func TestAgreementCheckpointSurvivesReopenAndDetectsACommonReorg(t *testing.T) {
	for _, mode := range []string{"same-height", "higher-head"} {
		t.Run(mode, func(t *testing.T) {
			_, nodes, raw := agreementProber(t, 10, 10)
			file := filepath.Join(t.TempDir(), "status.db")
			s := checkpointStore(t, file)
			p := checkpointProber(t, raw, s, true)
			if r := p.Check(context.Background(), component(p, "node-agreement")); r.Status != OK {
				t.Fatal(r.Detail)
			}
			original := *checkpointSaved(t, p)
			s.db.Close()
			for _, node := range nodes {
				node.mu.Lock()
				node.fork = true
				if mode == "higher-head" {
					node.head++
				}
				node.mu.Unlock()
			}
			reopened := checkpointStore(t, file)
			fresh := checkpointProber(t, raw, reopened, false)
			if r := fresh.Check(context.Background(), component(fresh, "node-agreement")); r.Status != Down {
				t.Fatal("a shared finalized reorg passed after restart")
			}
			if *checkpointSaved(t, fresh) != original {
				t.Fatal("reopen/reorg replaced protected evidence")
			}
		})
	}
}

func TestAgreementEndpointChangesAndCompatibleManifestPinsDoNotResetCheckpointScope(t *testing.T) {
	_, _, raw := agreementProber(t, 10, 10)
	var original agreementConfig
	if err := json.Unmarshal(raw, &original); err != nil {
		t.Fatal(err)
	}
	changed := original
	changed.Nodes = []agreementNode{{ID: "new-a", URL: "https://new-a.invalid"}, {ID: "new-b", URL: "https://new-b.invalid"}}
	changed.Expected.ManifestSHA256 = strings.Repeat("1", 64)
	if agreementNamespaceFor(original.Expected) != agreementNamespaceFor(changed.Expected) {
		t.Fatal("endpoint or compatible source-release change reset ledger/epoch authority")
	}
	_, _, replacement := agreementProber(t, 12, 10)
	file := filepath.Join(t.TempDir(), "status.db")
	s := checkpointStore(t, file)
	p := checkpointProber(t, raw, s, true)
	if r := p.Check(context.Background(), component(p, "node-agreement")); r.Status != OK {
		t.Fatal(r.Detail)
	}
	q := checkpointProber(t, replacement, s, false)
	if r := q.Check(context.Background(), component(q, "node-agreement")); r.Status != OK {
		t.Fatal(r.Detail)
	}
	if checkpointSaved(t, q).Revision != 1 {
		t.Fatal("unchanged checkpoint was rewritten after endpoint replacement")
	}
}

func TestAgreementRepeatedObservationsDoNotRewriteProgressOrRevision(t *testing.T) {
	p, _, _ := agreementProber(t, 10, 10)
	c := component(p, "node-agreement")
	if r := p.Check(context.Background(), c); r.Status != OK {
		t.Fatal(r.Detail)
	}
	original := *checkpointSaved(t, p)
	var before, after int64
	if err := p.agreement.store.db.QueryRow("SELECT total_changes()").Scan(&before); err != nil {
		t.Fatal(err)
	}
	if r := p.Check(context.Background(), c); r.Status != OK {
		t.Fatal(r.Detail)
	}
	if err := p.agreement.store.db.QueryRow("SELECT total_changes()").Scan(&after); err != nil {
		t.Fatal(err)
	}
	if *checkpointSaved(t, p) != original || before != after {
		t.Fatal("unchanged observation rewrote checkpoint data")
	}
}

func TestAgreementBootstrapGrantIsOneUseAndCannotReplaceExistingEvidence(t *testing.T) {
	p, nodes, raw := agreementProber(t, 10, 10)
	c := component(p, "node-agreement")
	nodes[0].fault = "unavailable"
	if r := p.Check(context.Background(), c); r.Status != Down {
		t.Fatal("failed bootstrap passed")
	}
	nodes[0].fault = ""
	before := checkpointNodeReads(nodes)
	if r := p.Check(context.Background(), c); r.Status != Down || checkpointNodeReads(nodes) != before {
		t.Fatal("failed bootstrap was silently retried")
	}
	q := checkpointProber(t, raw, p.agreement.store, true)
	if r := q.Check(context.Background(), component(q, "node-agreement")); r.Status != OK {
		t.Fatal(r.Detail)
	}
	original := *checkpointSaved(t, q)
	before = checkpointNodeReads(nodes)
	repeated := checkpointProber(t, raw, p.agreement.store, true)
	if r := repeated.Check(context.Background(), component(repeated, "node-agreement")); r.Status != Down || checkpointNodeReads(nodes) != before || *checkpointSaved(t, q) != original {
		t.Fatal("bootstrap could replace an existing checkpoint")
	}
}

func TestAgreementCorruptOrUnsupportedRowsRemainHeld(t *testing.T) {
	for _, change := range []string{
		`schema=2`, `scope='damaged-key'`, `chain_id='01'`, `genesis_hash='unknown'`, `epoch_sha256='unknown'`,
		`block_number='0x00a'`, `block_number='0x0'`, `block_hash='unknown'`, `progressed_at=0`, `progressed_at=99999999999`, `revision=0`,
	} {
		t.Run(change, func(t *testing.T) {
			p, nodes, raw := agreementProber(t, 10, 10)
			if r := p.Check(context.Background(), component(p, "node-agreement")); r.Status != OK {
				t.Fatal(r.Detail)
			}
			if _, err := p.agreement.store.db.Exec("UPDATE agreement_checkpoints SET " + change); err != nil {
				t.Fatal(err)
			}
			original := checkpointSnapshot(t, p.agreement.store)
			before := checkpointNodeReads(nodes)
			fresh := checkpointProber(t, raw, p.agreement.store, false)
			if r := fresh.Check(context.Background(), component(fresh, "node-agreement")); r.Status != Down {
				t.Fatal("invalid record passed")
			}
			if checkpointSnapshot(t, p.agreement.store) != original || checkpointNodeReads(nodes) != before {
				t.Fatal("invalid evidence was changed or bypassed")
			}
		})
	}
}

func TestAgreementWriteFailureNeverAdvancesMemoryOrSavedAnchor(t *testing.T) {
	p, nodes, _ := agreementProber(t, 10, 10)
	c := component(p, "node-agreement")
	if r := p.Check(context.Background(), c); r.Status != OK {
		t.Fatal(r.Detail)
	}
	original := *checkpointSaved(t, p)
	_, err := p.agreement.store.db.Exec(`CREATE TRIGGER checkpoint_write_refusal BEFORE UPDATE ON agreement_checkpoints
BEGIN SELECT RAISE(ABORT,'private-fixture-diagnostic'); END;`)
	if err != nil {
		t.Fatal(err)
	}
	for _, node := range nodes {
		node.mu.Lock()
		node.head++
		node.mu.Unlock()
	}
	r := p.Check(context.Background(), c)
	if r.Status != Down || strings.Contains(r.Detail, "private-fixture-diagnostic") {
		t.Fatal("failed checkpoint write looked healthy or exposed a private error")
	}
	if *checkpointSaved(t, p) != original || p.agreement.last != original.Block {
		t.Fatal("failed write advanced the saved or memory anchor")
	}
}

func TestAgreementCheckpointRequiresAcknowledgedDurabilityAndStorage(t *testing.T) {
	for _, mode := range []string{"synchronous-off", "closed", "deleted-row"} {
		t.Run(mode, func(t *testing.T) {
			p, _, _ := agreementProber(t, 10, 10)
			c := component(p, "node-agreement")
			if r := p.Check(context.Background(), c); r.Status != OK {
				t.Fatal(r.Detail)
			}
			original := p.agreement.last
			switch mode {
			case "synchronous-off":
				p.agreement.store.db.Exec("PRAGMA synchronous=OFF")
			case "closed":
				p.agreement.store.db.Close()
			case "deleted-row":
				p.agreement.store.db.Exec("DELETE FROM agreement_checkpoints")
			}
			if r := p.Check(context.Background(), c); r.Status != Down || p.agreement.last != original {
				t.Fatal("lost or unsafe storage could reset the retained anchor")
			}
		})
	}
}

func TestAgreementCheckpointCompareAndAdvanceSerializesIndependentWriters(t *testing.T) {
	p, _, _ := agreementProber(t, 10, 10)
	if r := p.Check(context.Background(), component(p, "node-agreement")); r.Status != OK {
		t.Fatal(r.Detail)
	}
	s := p.agreement.store
	original := checkpointSaved(t, p)
	var seq int
	var name, file string
	if err := s.db.QueryRow("PRAGMA database_list").Scan(&seq, &name, &file); err != nil {
		t.Fatal(err)
	}
	other := checkpointStore(t, file)
	start := make(chan struct{})
	results := make(chan error, 2)
	var wg sync.WaitGroup
	for i, store := range []*Store{s, other} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			_, err := store.advanceAgreementCheckpoint(context.Background(), original.Namespace, original, agreementBlock{fmt.Sprintf("0x%x", 11+i), agreementBlockHash(uint64(11+i), false)}, false)
			results <- err
		}()
	}
	close(start)
	wg.Wait()
	close(results)
	successes := 0
	for err := range results {
		if err == nil {
			successes++
		}
	}
	if successes != 1 {
		t.Fatalf("stale writer replaced another checkpoint: %d acknowledgments", successes)
	}
	saved := checkpointSaved(t, p)
	if saved.Revision != 2 {
		t.Fatal("unexpected checkpoint revision")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := s.advanceAgreementCheckpoint(ctx, saved.Namespace, saved, agreementBlock{"0xd", agreementBlockHash(13, false)}, false); err == nil || *checkpointSaved(t, p) != *saved {
		t.Fatal("canceled transition changed evidence")
	}
}

func TestAgreementScopeCapacityAndPruningNeverEvictProtectedAnchors(t *testing.T) {
	p, nodes, _ := agreementProber(t, 10, 10)
	s := p.agreement.store
	e := p.agreement.config.Expected
	for i := 0; i < maxAgreementScopes; i++ {
		hash := sha256.Sum256([]byte(fmt.Sprintf("synthetic-retained-epoch-%d", i)))
		ns := agreementNamespace{e.ChainID, e.GenesisHash, hex.EncodeToString(hash[:])}
		if _, err := s.advanceAgreementCheckpoint(context.Background(), ns, nil, agreementBlock{"0xa", agreementBlockHash(10, false)}, true); err != nil {
			t.Fatal(err)
		}
	}
	before := checkpointSnapshot(t, s)
	reads := checkpointNodeReads(nodes)
	if r := p.Check(context.Background(), component(p, "node-agreement")); r.Status != Down || checkpointNodeReads(nodes) != reads {
		t.Fatal("full capacity could authorize a new scope")
	}
	if err := s.Prune(time.Now().Add(24 * time.Hour)); err != nil {
		t.Fatal(err)
	}
	if checkpointSnapshot(t, s) != before {
		t.Fatal("history pruning evicted a protected checkpoint")
	}
}

// This child uses only the parent test's new database, synthetic policy and
// loopback endpoints. It never runs ordinary probes, SMTP or a real node.
func TestAgreementCheckpointOwnedChild(t *testing.T) {
	mode := os.Getenv("ZVM_STATUS_CHECKPOINT_CHILD")
	if mode == "" {
		return
	}
	policy := os.Getenv("ZVM_STATUS_CHECKPOINT_POLICY")
	database := os.Getenv("ZVM_STATUS_CHECKPOINT_DATABASE")
	if mode == "bootstrap-command" {
		flag.CommandLine = flag.NewFlagSet("owned-status-fixture", flag.ExitOnError)
		os.Args = []string{"owned-status-fixture", "-agreement-config=" + policy, "-db=" + database, "-agreement-bootstrap"}
		main()
		return
	}
	if mode != "unclosed-writer" {
		t.Fatal("unknown owned child mode")
	}
	raw, err := os.ReadFile(policy)
	if err != nil {
		t.Fatal(err)
	}
	store, err := OpenStore(database)
	if err != nil {
		t.Fatal(err)
	}
	p := checkpointProber(t, raw, store, true)
	if _, err := p.agreement.check(context.Background()); err != nil {
		t.Fatal(err)
	}
	fmt.Println("OWNED_CHECKPOINT_COMMITTED")
	select {}
}

func checkpointChild(t *testing.T, mode, policy, database string) (*exec.Cmd, context.CancelFunc) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestAgreementCheckpointOwnedChild$")
	cmd.Env = append(os.Environ(), "ZVM_STATUS_CHECKPOINT_CHILD="+mode, "ZVM_STATUS_CHECKPOINT_POLICY="+policy, "ZVM_STATUS_CHECKPOINT_DATABASE="+database)
	return cmd, cancel
}

func TestAgreementCommittedCheckpointSurvivesAnOwnedProcessKill(t *testing.T) {
	_, nodes, raw := agreementProber(t, 10, 10)
	dir := t.TempDir()
	policy := filepath.Join(dir, "policy.json")
	database := filepath.Join(dir, "status.db")
	if err := os.WriteFile(policy, raw, 0600); err != nil {
		t.Fatal(err)
	}
	cmd, cancel := checkpointChild(t, "unclosed-writer", policy, database)
	defer cancel()
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { cmd.Process.Kill(); cmd.Wait() }()
	line, err := bufio.NewReader(io.LimitReader(stdout, 4096)).ReadString('\n')
	if err != nil || line != "OWNED_CHECKPOINT_COMMITTED\n" {
		t.Fatal("owned child did not acknowledge a committed checkpoint")
	}
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err == nil {
		t.Fatal("owned child did not exit from termination")
	}
	for _, node := range nodes {
		node.mu.Lock()
		node.head++
		node.fork = true
		node.mu.Unlock()
	}
	s := checkpointStore(t, database)
	fresh := checkpointProber(t, raw, s, false)
	original := *checkpointSaved(t, fresh)
	if original.Block.Number != "0xa" {
		t.Fatal("committed block was lost during process termination")
	}
	if r := fresh.Check(context.Background(), component(fresh, "node-agreement")); r.Status != Down || *checkpointSaved(t, fresh) != original {
		t.Fatal("restart after an unclosed writer erased reorg evidence")
	}
}

func TestAgreementBootstrapCommandCreatesOnceAndDoesNotReplace(t *testing.T) {
	_, _, raw := agreementProber(t, 10, 10)
	dir := t.TempDir()
	policy := filepath.Join(dir, "policy.json")
	database := filepath.Join(dir, "status.db")
	if err := os.WriteFile(policy, raw, 0600); err != nil {
		t.Fatal(err)
	}
	cmd, cancel := checkpointChild(t, "bootstrap-command", policy, database)
	output, err := cmd.CombinedOutput()
	cancel()
	if err != nil || !strings.Contains(string(output), "Agreement checkpoint initialized.") {
		t.Fatalf("owned bootstrap command failed: %s", output)
	}
	s := checkpointStore(t, database)
	original := checkpointSnapshot(t, s)
	s.db.Close()
	cmd, cancel = checkpointChild(t, "bootstrap-command", policy, database)
	_, err = cmd.CombinedOutput()
	cancel()
	if err == nil {
		t.Fatal("bootstrap command overwrote an existing scope")
	}
	reopened := checkpointStore(t, database)
	if checkpointSnapshot(t, reopened) != original {
		t.Fatal("refused bootstrap modified saved evidence")
	}
}

func TestAgreementRestartRetainsAgeAndAcceptsCanonicalProgress(t *testing.T) {
	_, nodes, raw := agreementProber(t, 10, 10)
	file := filepath.Join(t.TempDir(), "status.db")
	s := checkpointStore(t, file)
	p := checkpointProber(t, raw, s, true)
	if r := p.Check(context.Background(), component(p, "node-agreement")); r.Status != OK {
		t.Fatal(r.Detail)
	}
	if _, err := s.db.Exec("UPDATE agreement_checkpoints SET progressed_at=?", time.Now().Add(-4*time.Minute).Unix()); err != nil {
		t.Fatal(err)
	}
	old := *checkpointSaved(t, p)
	s.db.Close()
	reopened := checkpointStore(t, file)
	fresh := checkpointProber(t, raw, reopened, false)
	c := component(fresh, "node-agreement")
	if r := fresh.Check(context.Background(), c); r.Status != Degraded || *checkpointSaved(t, fresh) != old {
		t.Fatal("restart refreshed a stalled checkpoint")
	}
	for _, node := range nodes {
		node.mu.Lock()
		node.head++
		node.mu.Unlock()
	}
	if r := fresh.Check(context.Background(), c); r.Status != OK {
		t.Fatal(r.Detail)
	}
	next := checkpointSaved(t, fresh)
	if next.Revision != old.Revision+1 || next.Block.Number != "0xb" || next.MovedAt <= old.MovedAt {
		t.Fatal("canonical progress was not committed after restart")
	}
}

// Transform only public synthetic message bytes. These are independently
// supplied digest fixtures for the monitor, not release-signature qualification.
func checkpointChangedMessage(t *testing.T, assertion json.RawMessage, epochChange bool) (json.RawMessage, string, string) {
	t.Helper()
	var envelope map[string]json.RawMessage
	if err := json.Unmarshal(assertion, &envelope); err != nil {
		t.Fatal(err)
	}
	var encoded string
	json.Unmarshal(envelope["signingMessage"], &encoded)
	message, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		t.Fatal(err)
	}
	var manifest struct {
		Epoch        json.RawMessage
		Contracts    json.RawMessage
		Repositories []struct{ Commit string }
	}
	if err := json.Unmarshal(bytesAfterDomain(message), &manifest); err != nil {
		t.Fatal(err)
	}
	if epochChange {
		var epoch struct{ ID string }
		json.Unmarshal(manifest.Epoch, &epoch)
		old := []byte(`"id":"` + epoch.ID + `"`)
		next := []byte(`"id":"` + strings.Repeat("6", 64) + `"`)
		if bytes.Count(message, old) != 1 {
			t.Fatal("ambiguous synthetic epoch")
		}
		message = bytes.Replace(message, old, next, 1)
	} else {
		commit := ""
		for _, repository := range manifest.Repositories {
			if repository.Commit != "" {
				commit = repository.Commit
				break
			}
		}
		if commit == "" {
			t.Fatal("synthetic source commit missing")
		}
		old := []byte(`"commit":"` + commit + `"`)
		next := []byte(`"commit":"` + strings.Repeat("b", len(commit)) + `"`)
		if bytes.Count(message, old) != 1 {
			t.Fatal("ambiguous synthetic source commit")
		}
		message = bytes.Replace(message, old, next, 1)
	}
	if err := json.Unmarshal(bytesAfterDomain(message), &manifest); err != nil {
		t.Fatal(err)
	}
	manifestDigest := sha256.Sum256(bytesAfterDomain(message))
	epochBody, _ := json.Marshal(struct {
		Epoch     json.RawMessage `json:"epoch"`
		Contracts json.RawMessage `json:"contracts"`
	}{manifest.Epoch, manifest.Contracts})
	epochDigest := sha256.Sum256(append([]byte("ZVM chain epoch v1\n"), epochBody...))
	manifestPin, epochPin := hex.EncodeToString(manifestDigest[:]), hex.EncodeToString(epochDigest[:])
	envelope["signingMessage"], _ = json.Marshal(base64.StdEncoding.EncodeToString(message))
	envelope["manifestSha256"], _ = json.Marshal(manifestPin)
	envelope["epochSha256"], _ = json.Marshal(epochPin)
	raw, err := json.Marshal(envelope)
	if err != nil {
		t.Fatal(err)
	}
	return raw, manifestPin, epochPin
}

func TestAgreementCompatibleReleaseRetainsCheckpointAndNewEpochKeepsOldRows(t *testing.T) {
	for _, changeEpoch := range []bool{false, true} {
		t.Run(fmt.Sprintf("epoch-change-%t", changeEpoch), func(t *testing.T) {
			p, nodes, raw := agreementProber(t, 10, 10)
			if r := p.Check(context.Background(), component(p, "node-agreement")); r.Status != OK {
				t.Fatal(r.Detail)
			}
			original := *checkpointSaved(t, p)
			assertion, manifestPin, epochPin := checkpointChangedMessage(t, nodes[0].assertion, changeEpoch)
			for _, node := range nodes {
				node.mu.Lock()
				node.assertion = assertion
				if changeEpoch {
					node.head = 5
				}
				node.mu.Unlock()
			}
			var cfg agreementConfig
			json.Unmarshal(raw, &cfg)
			cfg.Expected.ManifestSHA256 = manifestPin
			cfg.Expected.EpochSHA256 = epochPin
			policy, _ := json.Marshal(cfg)
			fresh := checkpointProber(t, policy, p.agreement.store, false)
			r := fresh.Check(context.Background(), component(fresh, "node-agreement"))
			if changeEpoch {
				if r.Status != Down {
					t.Fatal("new reset epoch bootstrapped implicitly")
				}
				fresh = checkpointProber(t, policy, p.agreement.store, true)
				r = fresh.Check(context.Background(), component(fresh, "node-agreement"))
				if r.Status != OK || checkpointSaved(t, fresh).Block.Number != "0x5" {
					t.Fatal("explicit new epoch initialization failed", r.Detail)
				}
			} else if r.Status != OK || *checkpointSaved(t, fresh) != original {
				t.Fatal("compatible source-release change reset the same-epoch checkpoint", r.Detail)
			}
			retained, err := p.agreement.store.agreementCheckpoint(context.Background(), original.Namespace)
			if err != nil || retained == nil || *retained != original {
				t.Fatal("old epoch evidence was overwritten")
			}
		})
	}
}

func TestAgreementLegacyHistoryRemainsAndCannotBecomeAnAuthoritativeAnchor(t *testing.T) {
	_, nodes, raw := agreementProber(t, 10, 10)
	file := filepath.Join(t.TempDir(), "status.db")
	s := checkpointStore(t, file)
	if err := s.Record("node-agreement", time.Now(), Result{Status: OK, Detail: "legacy observation at block 10"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec("DROP TABLE agreement_checkpoints"); err != nil {
		t.Fatal(err)
	}
	s.db.Close()
	reopened := checkpointStore(t, file)
	p := checkpointProber(t, raw, reopened, false)
	before := checkpointNodeReads(nodes)
	if r := p.Check(context.Background(), component(p, "node-agreement")); r.Status != Down || checkpointNodeReads(nodes) != before {
		t.Fatal("legacy history invented a checkpoint")
	}
	var rows int
	if err := reopened.db.QueryRow("SELECT count(*) FROM checks").Scan(&rows); err != nil || rows != 1 {
		t.Fatal("schema addition lost legacy history")
	}
}

func TestAgreementOversizedStoredFieldsCannotBeIgnored(t *testing.T) {
	p, nodes, raw := agreementProber(t, 10, 10)
	if r := p.Check(context.Background(), component(p, "node-agreement")); r.Status != OK {
		t.Fatal(r.Detail)
	}
	if _, err := p.agreement.store.db.Exec("UPDATE agreement_checkpoints SET block_hash=?", strings.Repeat("f", 1<<20)); err != nil {
		t.Fatal(err)
	}
	before := checkpointNodeReads(nodes)
	fresh := checkpointProber(t, raw, p.agreement.store, false)
	if r := fresh.Check(context.Background(), component(fresh, "node-agreement")); r.Status != Down || checkpointNodeReads(nodes) != before {
		t.Fatal("oversized saved evidence was ignored")
	}
	var size int
	if err := p.agreement.store.db.QueryRow("SELECT length(block_hash) FROM agreement_checkpoints").Scan(&size); err != nil || size != 1<<20 {
		t.Fatal("oversized saved evidence was changed")
	}
}
