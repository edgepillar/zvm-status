package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const agreementLimit = 1 << 20
const maxAgreementReleases = 8
const agreementLoadedRollupSchema = 3

type agreementExpected struct {
	ChainID            string `json:"chainId"`
	GenesisHash        string `json:"genesisHash"`
	RollupSHA256       string `json:"rollupSha256"`
	ManifestSHA256     string `json:"manifestSha256,omitempty"`
	EpochSHA256        string `json:"epochSha256"`
	LoadedRollupSHA256 string `json:"loadedRollupSha256,omitempty"`
}

type agreementNode struct {
	ID  string `json:"id"`
	URL string `json:"url"`
}

type agreementConfig struct {
	Schema   int                `json:"schema"`
	Expected agreementExpected  `json:"expected"`
	Nodes    []agreementNode    `json:"nodes"`
	Releases []agreementRelease `json:"releases,omitempty"`
}

type agreementRelease struct {
	ID             string `json:"id"`
	ManifestSHA256 string `json:"manifestSha256"`
}

type agreementBlock struct {
	Number string `json:"number"`
	Hash   string `json:"hash"`
}

type agreementProbe struct {
	config           agreementConfig
	client           *http.Client
	store            *Store
	initialize       bool
	checkMu          sync.Mutex
	mu               sync.Mutex
	last             agreementBlock
	moved            time.Time
	acceptedReleases map[string]string // fixed independent manifest digest -> public alias
}

var agreementID = regexp.MustCompile(`^[a-z][a-z0-9-]{0,31}$`)

func agreementDigest(s string) bool {
	if len(s) != 64 || strings.ToLower(s) != s || s == strings.Repeat("0", 64) {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil
}

func agreementHash(s string) bool { return strings.HasPrefix(s, "0x") && agreementDigest(s[2:]) }

func agreementChainID(s string) bool {
	chain, err := strconv.ParseUint(s, 10, 64)
	return err == nil && chain > 0 && strconv.FormatUint(chain, 10) == s
}

func agreementQuantity(s string) (uint64, error) {
	if !strings.HasPrefix(s, "0x") || len(s) < 3 || len(s) > 18 {
		return 0, errors.New("invalid block quantity")
	}
	n, err := strconv.ParseUint(s[2:], 16, 64)
	if err != nil || "0x"+strconv.FormatUint(n, 16) != s {
		return 0, errors.New("invalid block quantity")
	}
	return n, nil
}

// Reject duplicate keys, excessive nesting and trailing values before decoding
// typed fields. RPCs and /api/info may add fields; the local policy may not.
func agreementJSON(raw []byte, out any, strict bool) error {
	if len(raw) == 0 || len(raw) > agreementLimit || !utf8.Valid(raw) {
		return errors.New("invalid observation size")
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	var value func(int) error
	value = func(depth int) error {
		if depth > 32 {
			return errors.New("observation nesting limit")
		}
		token, err := d.Token()
		if err != nil {
			return err
		}
		switch token {
		case json.Delim('{'):
			keys := map[string]bool{}
			for d.More() {
				key, err := d.Token()
				name, ok := key.(string)
				if err != nil || !ok || keys[name] {
					return errors.New("ambiguous observation object")
				}
				keys[name] = true
				if err := value(depth + 1); err != nil {
					return err
				}
			}
			_, err = d.Token()
			return err
		case json.Delim('['):
			for d.More() {
				if err := value(depth + 1); err != nil {
					return err
				}
			}
			_, err = d.Token()
			return err
		}
		return nil
	}
	if err := value(0); err != nil {
		return errors.New("invalid or ambiguous JSON observation")
	}
	if _, err := d.Token(); err != io.EOF {
		return errors.New("trailing observation data")
	}
	d = json.NewDecoder(bytes.NewReader(raw))
	if strict {
		d.DisallowUnknownFields()
	}
	if err := d.Decode(out); err != nil {
		return errors.New("invalid observation fields")
	}
	return nil
}

func agreementKeys(raw []byte, keys ...string) bool {
	var object map[string]json.RawMessage
	if json.Unmarshal(raw, &object) != nil || len(object) != len(keys) {
		return false
	}
	for _, key := range keys {
		if _, exists := object[key]; !exists {
			return false
		}
	}
	return true
}

// Agreement is explicitly configured. Expected digests must come from a
// separately verified release, never from the nodes this probe is checking.
func (p *Prober) WithAgreement(raw []byte) error {
	if p.agreement != nil {
		return errors.New("agreement configuration is fixed for this process")
	}
	var cfg agreementConfig
	if len(raw) > 64<<10 || agreementJSON(raw, &cfg, true) != nil || cfg.Schema < 1 || cfg.Schema > agreementLoadedRollupSchema || len(cfg.Nodes) < 2 || len(cfg.Nodes) > 8 {
		return errors.New("agreement configuration requires schema 1, 2 or 3 and two to eight nodes")
	}
	var fields map[string]json.RawMessage
	_ = json.Unmarshal(raw, &fields)
	var entries []json.RawMessage
	_ = json.Unmarshal(fields["nodes"], &entries)
	accepted := map[string]string{}
	if cfg.Schema == 1 {
		if !agreementKeys(raw, "schema", "expected", "nodes") || !agreementKeys(fields["expected"], "chainId", "genesisHash", "rollupSha256", "manifestSha256", "epochSha256") || !agreementDigest(cfg.Expected.ManifestSHA256) {
			return errors.New("agreement configuration fields must match the exact schema")
		}
		accepted[cfg.Expected.ManifestSHA256] = ""
	} else {
		expectedKeys := []string{"chainId", "genesisHash", "rollupSha256", "epochSha256"}
		if cfg.Schema == agreementLoadedRollupSchema {
			expectedKeys = append(expectedKeys, "loadedRollupSha256")
			if !agreementDigest(cfg.Expected.LoadedRollupSHA256) {
				return errors.New("agreement schema 3 requires an independent loaded rollup fingerprint")
			}
		}
		if !agreementKeys(raw, "schema", "expected", "nodes", "releases") || !agreementKeys(fields["expected"], expectedKeys...) || len(cfg.Releases) == 0 || len(cfg.Releases) > maxAgreementReleases {
			return errors.New("agreement cohort policy requires one to eight independently accepted releases")
		}
		var releases []json.RawMessage
		_ = json.Unmarshal(fields["releases"], &releases)
		ids := map[string]bool{}
		for i, release := range cfg.Releases {
			if !agreementKeys(releases[i], "id", "manifestSha256") || !agreementID.MatchString(release.ID) || ids[release.ID] || !agreementDigest(release.ManifestSHA256) {
				return errors.New("agreement release aliases and manifest pins must be exact, unique and bounded")
			}
			if _, exists := accepted[release.ManifestSHA256]; exists {
				return errors.New("agreement releases cannot repeat a manifest pin")
			}
			ids[release.ID] = true
			accepted[release.ManifestSHA256] = release.ID
		}
	}
	if len(accepted) == 0 {
		return errors.New("agreement configuration fields must match the exact schema")
	}
	for _, entry := range entries {
		if !agreementKeys(entry, "id", "url") {
			return errors.New("agreement node fields must match the exact schema")
		}
	}
	if !agreementChainID(cfg.Expected.ChainID) || !agreementHash(cfg.Expected.GenesisHash) || !agreementDigest(cfg.Expected.RollupSHA256) || !agreementDigest(cfg.Expected.EpochSHA256) {
		return errors.New("agreement configuration requires independent chain, genesis, rollup, manifest and epoch pins")
	}
	ids, targets := map[string]bool{}, map[string]bool{}
	for i, node := range cfg.Nodes {
		u, err := url.Parse(node.URL)
		if !agreementID.MatchString(node.ID) || ids[node.ID] || err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.Opaque != "" || u.RawPath != "" {
			return errors.New("agreement nodes need unique public aliases and credential-free HTTP base URLs")
		}
		u.Host = strings.ToLower(u.Host)
		if (u.Scheme == "https" && u.Port() == "443") || (u.Scheme == "http" && u.Port() == "80") {
			u.Host = strings.TrimSuffix(u.Host, ":"+u.Port())
		}
		u.Path = strings.TrimRight(u.Path, "/")
		if u.Path != "" && path.Clean(u.Path) != u.Path {
			return errors.New("invalid agreement node base path")
		}
		target := u.String()
		if targets[target] {
			return errors.New("agreement nodes cannot repeat the same endpoint")
		}
		ids[node.ID], targets[target] = true, true
		cfg.Nodes[i].URL = target
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.MaxConnsPerHost, transport.MaxIdleConnsPerHost = 2, 2
	transport.MaxResponseHeaderBytes = 16 << 10
	transport.ResponseHeaderTimeout = 5 * time.Second
	p.agreement = &agreementProbe{config: cfg, acceptedReleases: accepted, client: &http.Client{Transport: transport,
		Timeout: 12 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
	return nil
}

func readAgreementConfig(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, errors.New("cannot read agreement configuration")
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() || st.Size() > 64<<10 {
		return nil, errors.New("agreement configuration must be a bounded regular file")
	}
	raw, err := io.ReadAll(io.LimitReader(f, (64<<10)+1))
	if err != nil || len(raw) > 64<<10 {
		return nil, errors.New("cannot read bounded agreement configuration")
	}
	return raw, nil
}

func (a *agreementProbe) request(ctx context.Context, node agreementNode, path string, body []byte, out any) error {
	method := http.MethodGet
	if body != nil {
		method = http.MethodPost
	}
	req, err := http.NewRequestWithContext(ctx, method, node.URL+path, bytes.NewReader(body))
	if err != nil {
		return errors.New("invalid agreement request")
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Cache-Control", "no-cache")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := a.client.Do(req)
	if err != nil {
		return errors.New("agreement endpoint unavailable")
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return errors.New("agreement endpoint refused observation")
	}
	raw, err := io.ReadAll(io.LimitReader(res.Body, agreementLimit+1))
	if err != nil || len(raw) > agreementLimit {
		return errors.New("agreement response incomplete or oversized")
	}
	return agreementJSON(raw, out, false)
}

func (a *agreementProbe) rpc(ctx context.Context, node agreementNode, method string, params any, out any) error {
	body, _ := json.Marshal(struct {
		Version string `json:"jsonrpc"`
		ID      int    `json:"id"`
		Method  string `json:"method"`
		Params  any    `json:"params"`
	}{"2.0", 1, method, params})
	var reply struct {
		Version string          `json:"jsonrpc"`
		ID      json.RawMessage `json:"id"`
		Result  json.RawMessage `json:"result"`
		Error   json.RawMessage `json:"error"`
	}
	var fields map[string]json.RawMessage
	if a.request(ctx, node, "/rpc", body, &fields) != nil {
		return errors.New("invalid agreement RPC observation")
	}
	// JSON-RPC field names are case-sensitive. Decode only exact names so a
	// case-insensitive struct alias cannot choose another result or request ID.
	for _, key := range []string{"jsonrpc", "id", "result"} {
		if _, exists := fields[key]; !exists {
			return errors.New("missing agreement RPC field")
		}
	}
	canonical, _ := json.Marshal(map[string]json.RawMessage{"jsonrpc": fields["jsonrpc"], "id": fields["id"], "result": fields["result"], "error": fields["error"]})
	if agreementJSON(canonical, &reply, false) != nil || reply.Version != "2.0" || string(reply.ID) != "1" || len(reply.Result) == 0 || string(reply.Result) == "null" || (len(reply.Error) != 0 && string(reply.Error) != "null") || agreementJSON(reply.Result, out, false) != nil {
		return errors.New("invalid agreement RPC observation")
	}
	return nil
}

func (a *agreementProbe) block(ctx context.Context, node agreementNode, tag string) (agreementBlock, error) {
	var block agreementBlock
	var fields map[string]json.RawMessage
	if a.rpc(ctx, node, "eth_getBlockByNumber", []any{tag, false}, &fields) != nil || agreementJSON(fields["number"], &block.Number, false) != nil || agreementJSON(fields["hash"], &block.Hash, false) != nil || !agreementHash(block.Hash) {
		return block, errors.New("finalized block observation unavailable")
	}
	if _, err := agreementQuantity(block.Number); err != nil || (strings.HasPrefix(tag, "0x") && block.Number != tag) {
		return block, errors.New("wrong block number returned")
	}
	return block, nil
}

func (a *agreementProbe) identity(ctx context.Context, node agreementNode) (string, error) {
	e := a.config.Expected
	var fields map[string]json.RawMessage
	var l2 struct {
		ChainID     json.RawMessage `json:"chainId"`
		GenesisHash string          `json:"genesisHash"`
	}
	if a.request(ctx, node, "/api/info", nil, &fields) != nil || agreementJSON(fields["l2"], &l2, false) != nil || string(l2.ChainID) != e.ChainID || l2.GenesisHash != e.GenesisHash {
		return "", errors.New("node identity disagrees with independent pins")
	}
	protocol, err := readProtocolObservation(fields)
	if err != nil {
		return "", err
	}
	var assertion struct {
		Schema         int    `json:"schema"`
		SigningMessage string `json:"signingMessage"`
		ManifestSHA256 string `json:"manifestSha256"`
		EpochSHA256    string `json:"epochSha256"`
	}
	var releaseFields map[string]json.RawMessage
	if a.request(ctx, node, "/api/release", nil, &releaseFields) != nil {
		return "", errors.New("release declaration disagrees with independent pins")
	}
	// Decode only the exact public assertion names, so aliases cannot select
	// a different declared message, epoch or accepted source cohort.
	for _, key := range []string{"schema", "signingMessage", "manifestSha256", "epochSha256"} {
		if _, exists := releaseFields[key]; !exists {
			return "", errors.New("release declaration has missing identity fields")
		}
		for actual := range releaseFields {
			if strings.EqualFold(actual, key) && actual != key {
				return "", errors.New("release declaration has aliased identity fields")
			}
		}
	}
	selected, _ := json.Marshal(map[string]json.RawMessage{"schema": releaseFields["schema"], "signingMessage": releaseFields["signingMessage"], "manifestSha256": releaseFields["manifestSha256"], "epochSha256": releaseFields["epochSha256"]})
	if agreementJSON(selected, &assertion, false) != nil || assertion.Schema != 1 || assertion.EpochSHA256 != e.EpochSHA256 {
		return "", errors.New("release declaration disagrees with independent pins")
	}
	if _, accepted := a.acceptedReleases[assertion.ManifestSHA256]; !accepted {
		return "", errors.New("release declaration is outside independently accepted cohorts")
	}
	message, err := base64.StdEncoding.Strict().DecodeString(assertion.SigningMessage)
	const domain = "ZVM release manifest v1\n"
	if err != nil || base64.StdEncoding.EncodeToString(message) != assertion.SigningMessage || !bytes.HasPrefix(message, []byte(domain)) {
		return "", errors.New("invalid pinned release message")
	}
	body := message[len(domain):]
	digest := sha256.Sum256(body)
	var manifest struct {
		Schema    int                          `json:"schema"`
		Epoch     json.RawMessage              `json:"epoch"`
		Contracts json.RawMessage              `json:"contracts"`
		Files     []map[string]json.RawMessage `json:"files"`
	}
	if hex.EncodeToString(digest[:]) != assertion.ManifestSHA256 || agreementJSON(body, &manifest, false) != nil || manifest.Schema != 1 {
		return "", errors.New("release message does not match the pinned manifest")
	}
	var epoch struct {
		L1ChainID    string `json:"l1ChainId"`
		ChainID      string `json:"l2ChainId"`
		GenesisHash  string `json:"l2GenesisHash"`
		RollupSHA256 string `json:"rollupSha256"`
	}
	if agreementJSON(manifest.Epoch, &epoch, false) != nil || epoch.ChainID != e.ChainID || epoch.GenesisHash != e.GenesisHash || epoch.RollupSHA256 != e.RollupSHA256 {
		return "", errors.New("rollup configuration disagrees with independent pins")
	}
	epochBody, err := json.Marshal(struct {
		Epoch     json.RawMessage `json:"epoch"`
		Contracts json.RawMessage `json:"contracts"`
	}{manifest.Epoch, manifest.Contracts})
	epochDigest := sha256.Sum256(append([]byte("ZVM chain epoch v1\n"), epochBody...))
	if err != nil || hex.EncodeToString(epochDigest[:]) != e.EpochSHA256 {
		return "", errors.New("release epoch fingerprint disagrees with pinned message")
	}
	policySHA256, err := agreementProtocolPolicy(manifest.Files)
	if err != nil {
		return "", err
	}
	if policySHA256 != "" && (!protocol.enforced || protocol.policySHA256 != policySHA256) {
		return "", errors.New("node protocol enforcement disagrees with the pinned release policy")
	}
	if a.config.Schema == agreementLoadedRollupSchema {
		if !agreementChainID(epoch.L1ChainID) {
			return "", errors.New("pinned release epoch has no valid L1 chain ID")
		}
		if err := a.checkLoadedRollup(ctx, node, epoch.L1ChainID); err != nil {
			return "", err
		}
	}
	return assertion.ManifestSHA256, nil
}

func (a *agreementProbe) checkLoadedRollup(ctx context.Context, node agreementNode, l1ChainID string) error {
	var raw json.RawMessage
	var response struct {
		Schema             int    `json:"schema"`
		L1ChainID          string `json:"l1ChainId"`
		L2ChainID          string `json:"l2ChainId"`
		L2GenesisHash      string `json:"l2GenesisHash"`
		LoadedRollupSHA256 string `json:"loadedRollupSha256"`
	}
	if a.request(ctx, node, "/api/epoch", nil, &raw) != nil ||
		!agreementKeys(raw, "schema", "l1ChainId", "l2ChainId", "l2GenesisHash", "loadedRollupSha256") ||
		agreementJSON(raw, &response, true) != nil || response.Schema != 1 {
		return errors.New("loaded rollup observation is missing or invalid")
	}
	expected := a.config.Expected
	if response.L1ChainID != l1ChainID || response.L2ChainID != expected.ChainID ||
		response.L2GenesisHash != expected.GenesisHash || response.LoadedRollupSHA256 != expected.LoadedRollupSHA256 {
		return errors.New("loaded rollup observation disagrees with independent pins")
	}
	return nil
}

func (a *agreementProbe) each(fn func(int, agreementNode) error) error {
	var wg sync.WaitGroup
	errs := make([]error, len(a.config.Nodes))
	for i, node := range a.config.Nodes {
		wg.Add(1)
		go func() { defer wg.Done(); errs[i] = fn(i, node) }()
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			return fmt.Errorf("%s: %w", a.config.Nodes[i].ID, err)
		}
	}
	return nil
}

func (a *agreementProbe) check(ctx context.Context) (string, error) {
	a.checkMu.Lock()
	defer a.checkMu.Unlock()
	if err := ctx.Err(); err != nil {
		return "", errors.New("agreement check canceled")
	}
	a.mu.Lock()
	memory := a.last
	a.mu.Unlock()
	initialize := a.initialize
	a.initialize = false
	if a.store == nil {
		return "", errors.New("agreement checkpoint storage is not configured")
	}
	namespace := agreementNamespaceFor(a.config.Expected)
	saved, err := a.store.agreementCheckpoint(ctx, namespace)
	if err != nil {
		return "", err
	}
	if saved == nil && !initialize {
		return "", errors.New("agreement checkpoint is missing; explicit bootstrap or recovery is required")
	}
	if saved != nil && initialize {
		return "", errors.New("agreement checkpoint already exists; bootstrap cannot replace it")
	}
	previous := memory
	anchors := []agreementBlock{}
	if memory.Number != "" {
		anchors = append(anchors, memory)
	}
	if saved == nil && memory.Number != "" {
		return "", errors.New("saved agreement checkpoint disappeared; preserve the retained anchor")
	}
	if saved != nil {
		previous = saved.Block
		if memory.Number != "" {
			old, _ := agreementQuantity(memory.Number)
			durable, _ := agreementQuantity(saved.Block.Number)
			if durable < old || (durable == old && memory != saved.Block) {
				return "", errors.New("saved agreement checkpoint disagrees with the retained anchor")
			}
		}
		if saved.Block != memory {
			anchors = append(anchors, saved.Block)
		}
	}
	heads := make([]agreementBlock, len(a.config.Nodes))
	releases := make([]string, len(a.config.Nodes))
	if err := a.each(func(i int, node agreementNode) error {
		release, err := a.identity(ctx, node)
		if err != nil {
			return err
		}
		releases[i] = release
		var chain string
		if a.rpc(ctx, node, "eth_chainId", []any{}, &chain) != nil {
			return errors.New("RPC chain observation unavailable")
		}
		id, err := agreementQuantity(chain)
		if err != nil || strconv.FormatUint(id, 10) != a.config.Expected.ChainID {
			return errors.New("RPC chain disagrees with pinned identity")
		}
		genesis, err := a.block(ctx, node, "0x0")
		if err != nil || genesis.Hash != a.config.Expected.GenesisHash {
			return errors.New("RPC genesis disagrees with pinned identity")
		}
		heads[i], err = a.block(ctx, node, "finalized")
		return err
	}); err != nil {
		return "", err
	}
	common := ^uint64(0)
	for _, head := range heads {
		n, _ := agreementQuantity(head.Number)
		common = min(common, n)
	}
	if common == 0 {
		return "", errors.New("no common post-genesis finalized block")
	}
	tag := "0x" + strconv.FormatUint(common, 16)
	if previous.Number != "" {
		old, _ := agreementQuantity(previous.Number)
		if common < old {
			return "", errors.New("common finalized height regressed")
		}
	}
	blocks := make([]agreementBlock, len(heads))
	if err := a.each(func(i int, node agreementNode) error {
		block, err := a.block(ctx, node, tag)
		if err != nil {
			return err
		}
		anchor := block
		if heads[i].Number != tag {
			anchor, err = a.block(ctx, node, heads[i].Number)
		}
		if err != nil || anchor != heads[i] {
			return errors.New("finalized anchor changed during observation")
		}
		for _, previous := range anchors {
			old, err := a.block(ctx, node, previous.Number)
			if err != nil || old != previous {
				return errors.New("previous agreed finalized block changed")
			}
		}
		release, err := a.identity(ctx, node)
		if err != nil {
			return err
		}
		if release != releases[i] {
			return errors.New("node release cohort changed during observation")
		}
		finalized, err := a.block(ctx, node, "finalized")
		now, _ := agreementQuantity(finalized.Number)
		before, _ := agreementQuantity(heads[i].Number)
		if err != nil || now < before || (now == before && finalized != heads[i]) {
			return errors.New("finalized observation regressed or changed")
		}
		stable, err := a.block(ctx, node, heads[i].Number)
		if err != nil || stable != heads[i] {
			return errors.New("finalized anchor changed after identity recheck")
		}
		again, err := a.block(ctx, node, tag)
		if err != nil || again != block {
			return errors.New("common block changed during observation")
		}
		blocks[i] = block
		return nil
	}); err != nil {
		return "", err
	}
	for _, block := range blocks[1:] {
		if block != blocks[0] {
			return "", fmt.Errorf("nodes disagree at finalized block %d", common)
		}
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.last.Number != "" {
		old, _ := agreementQuantity(a.last.Number)
		if common < old || (common == old && a.last != blocks[0]) {
			return "", errors.New("agreed finalized history changed")
		}
	}
	committed, err := a.store.advanceAgreementCheckpoint(ctx, namespace, saved, blocks[0], initialize)
	if err != nil {
		return "", err
	}
	a.moved = time.Unix(committed.MovedAt, 0)
	a.last = blocks[0]
	detail := fmt.Sprintf("%d nodes agree at finalized block %d; release and rollup pins match", len(blocks), common)
	if time.Since(a.moved) > 3*time.Minute {
		detail = stalled + " at agreed finalized block " + strconv.FormatUint(common, 10)
	}
	if a.config.Schema == agreementLoadedRollupSchema {
		detail += ", loaded rollup fingerprint matches"
	}
	if a.config.Schema >= 2 {
		counts := map[string]int{}
		for _, pin := range releases {
			counts[a.acceptedReleases[pin]]++
		}
		ids := make([]string, 0, len(counts))
		for id := range counts {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		cohorts := make([]string, 0, len(ids))
		for _, id := range ids {
			cohorts = append(cohorts, fmt.Sprintf("%s=%d", id, counts[id]))
		}
		detail += "; accepted cohorts: " + strings.Join(cohorts, ", ")
	}
	return detail, nil
}
