package main

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math"
	"strconv"
	"time"
)

const maxAgreementScopes = 64

type agreementNamespace struct {
	ChainID     string `json:"chainId"`
	GenesisHash string `json:"genesisHash"`
	EpochSHA256 string `json:"epochSha256"`
}

func agreementNamespaceFor(e agreementExpected) agreementNamespace {
	return agreementNamespace{e.ChainID, e.GenesisHash, e.EpochSHA256}
}

func (n agreementNamespace) key() string {
	raw, _ := json.Marshal(n)
	hash := sha256.Sum256(append([]byte("ZVM status checkpoint scope v1\n"), raw...))
	return hex.EncodeToString(hash[:])
}

type agreementCheckpoint struct {
	Scope     string
	Schema    int64
	Namespace agreementNamespace
	Block     agreementBlock
	MovedAt   int64
	Revision  int64
}

func (c agreementCheckpoint) valid(now time.Time) bool {
	chain, err := strconv.ParseUint(c.Namespace.ChainID, 10, 64)
	height, heightErr := agreementQuantity(c.Block.Number)
	return c.Schema == 1 && err == nil && chain > 0 && strconv.FormatUint(chain, 10) == c.Namespace.ChainID &&
		agreementHash(c.Namespace.GenesisHash) && agreementDigest(c.Namespace.EpochSHA256) && c.Scope == c.Namespace.key() &&
		heightErr == nil && height > 0 && agreementHash(c.Block.Hash) && c.Revision > 0 && c.MovedAt > 0 && c.MovedAt <= now.Unix()
}

type agreementQuerier interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func agreementDurability(ctx context.Context, q agreementQuerier) error {
	var journal string
	var synchronous int
	if q.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&journal) != nil || q.QueryRowContext(ctx, "PRAGMA synchronous").Scan(&synchronous) != nil || journal != "wal" || synchronous != 2 {
		return errors.New("agreement checkpoint requires WAL and FULL synchronization")
	}
	return nil
}

// Validate the entire bounded table. A damaged key must not make its original
// scope appear empty and authorize a new checkpoint over unknown evidence.
func readAgreementCheckpoint(ctx context.Context, q agreementQuerier, namespace agreementNamespace) (*agreementCheckpoint, error) {
	if err := agreementDurability(ctx, q); err != nil {
		return nil, err
	}
	// Do not copy an oversized or wrongly typed SQLite value into Go before
	// validation. NULL from these guards is refused by the typed scan below.
	rows, err := q.QueryContext(ctx, `SELECT
CASE WHEN typeof(scope)='text' AND length(CAST(scope AS BLOB))=64 THEN scope END,
CASE WHEN typeof(schema)='integer' THEN schema END,
CASE WHEN typeof(chain_id)='text' AND length(CAST(chain_id AS BLOB))<=20 THEN chain_id END,
CASE WHEN typeof(genesis_hash)='text' AND length(CAST(genesis_hash AS BLOB))=66 THEN genesis_hash END,
CASE WHEN typeof(epoch_sha256)='text' AND length(CAST(epoch_sha256 AS BLOB))=64 THEN epoch_sha256 END,
CASE WHEN typeof(block_number)='text' AND length(CAST(block_number AS BLOB))<=18 THEN block_number END,
CASE WHEN typeof(block_hash)='text' AND length(CAST(block_hash AS BLOB))=66 THEN block_hash END,
CASE WHEN typeof(progressed_at)='integer' THEN progressed_at END,
CASE WHEN typeof(revision)='integer' THEN revision END
FROM agreement_checkpoints ORDER BY scope LIMIT 65`)
	if err != nil {
		return nil, errors.New("agreement checkpoint storage is unavailable")
	}
	defer rows.Close()
	var found *agreementCheckpoint
	count := 0
	for rows.Next() {
		var c agreementCheckpoint
		if err := rows.Scan(&c.Scope, &c.Schema, &c.Namespace.ChainID, &c.Namespace.GenesisHash, &c.Namespace.EpochSHA256, &c.Block.Number, &c.Block.Hash, &c.MovedAt, &c.Revision); err != nil || !c.valid(time.Now()) {
			return nil, errors.New("invalid agreement checkpoint evidence; preserve storage for recovery")
		}
		count++
		if count > maxAgreementScopes {
			return nil, errors.New("agreement checkpoint capacity requires retention review")
		}
		if c.Namespace == namespace {
			value := c
			found = &value
		}
	}
	if rows.Err() != nil {
		return nil, errors.New("agreement checkpoint read did not complete")
	}
	if found == nil && count == maxAgreementScopes {
		return nil, errors.New("agreement checkpoint capacity requires retention review")
	}
	return found, nil
}

func (s *Store) agreementCheckpoint(ctx context.Context, namespace agreementNamespace) (*agreementCheckpoint, error) {
	return readAgreementCheckpoint(ctx, s.db, namespace)
}

// The database transaction is short and never spans an HTTP request. The
// expected record is the one verified by the caller's completed observations.
func (s *Store) advanceAgreementCheckpoint(ctx context.Context, namespace agreementNamespace, expected *agreementCheckpoint, block agreementBlock, initialize bool) (*agreementCheckpoint, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, errors.New("cannot begin agreement checkpoint transaction")
	}
	defer tx.Rollback()
	current, err := readAgreementCheckpoint(ctx, tx, namespace)
	if err != nil {
		return nil, err
	}
	if (current == nil) != (expected == nil) || (current != nil && *current != *expected) {
		return nil, errors.New("agreement checkpoint changed during observation")
	}
	if initialize != (current == nil) {
		return nil, errors.New("agreement checkpoint initialization authority does not match storage")
	}
	next := agreementCheckpoint{Scope: namespace.key(), Schema: 1, Namespace: namespace, Block: block, MovedAt: time.Now().Unix(), Revision: 1}
	changed := true
	if current != nil {
		height, err := agreementQuantity(block.Number)
		old, oldErr := agreementQuantity(current.Block.Number)
		if err != nil || oldErr != nil || height < old || (height == old && block != current.Block) {
			return nil, errors.New("agreement checkpoint would replace finalized history")
		}
		if height == old {
			next = *current
			changed = false
		} else {
			if current.Revision == math.MaxInt64 {
				return nil, errors.New("agreement checkpoint revision capacity reached")
			}
			next.Revision = current.Revision + 1
		}
	}
	if !next.valid(time.Now()) || (current != nil && next.MovedAt < current.MovedAt) {
		return nil, errors.New("invalid agreement checkpoint transition")
	}
	if changed {
		var result sql.Result
		if current == nil {
			result, err = tx.ExecContext(ctx, `INSERT INTO agreement_checkpoints
(scope, schema, chain_id, genesis_hash, epoch_sha256, block_number, block_hash, progressed_at, revision)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`, next.Scope, next.Schema, next.Namespace.ChainID, next.Namespace.GenesisHash, next.Namespace.EpochSHA256, next.Block.Number, next.Block.Hash, next.MovedAt, next.Revision)
		} else {
			result, err = tx.ExecContext(ctx, `UPDATE agreement_checkpoints SET block_number=?, block_hash=?, progressed_at=?, revision=?
WHERE scope=? AND revision=? AND block_number=? AND block_hash=? AND progressed_at=?`, next.Block.Number, next.Block.Hash, next.MovedAt, next.Revision, next.Scope, current.Revision, current.Block.Number, current.Block.Hash, current.MovedAt)
		}
		if err != nil {
			return nil, errors.New("agreement checkpoint write failed; preserve the original record")
		}
		count, err := result.RowsAffected()
		if err != nil || count != 1 {
			return nil, errors.New("agreement checkpoint write was not acknowledged")
		}
	}
	if tx.Commit() != nil {
		return nil, errors.New("agreement checkpoint commit is uncertain; recheck saved evidence")
	}
	saved, err := s.agreementCheckpoint(ctx, namespace)
	if err != nil || saved == nil || *saved != next {
		return nil, errors.New("agreement checkpoint read-back did not match the committed record")
	}
	return saved, nil
}

// initialize is a one-use grant for the explicit bootstrap command. Normal
// service and -once checks require an existing validated checkpoint.
func (p *Prober) WithAgreementStore(store *Store, initialize bool) error {
	if p.agreement == nil || store == nil || p.agreement.store != nil {
		return errors.New("agreement checkpoint store cannot be attached")
	}
	p.agreement.store = store
	p.agreement.initialize = initialize
	return nil
}
