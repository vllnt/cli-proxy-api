// Package usagestats keeps persistent per-client-key usage counters and answers aggregate queries.
//
// Counters are aggregated per (bucket, key id, model, provider, effort) at three UTC-aligned
// granularities (5m, 1h, 1d). Records are added to an in-memory pending map and periodically added
// to a bbolt file in one short write transaction, so several processes (blue/green instances or the
// backfill importer) can share the file. Failures never affect request handling.
package usagestats

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"regexp"
	"strings"
	"time"

	coreusage "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
)

// Dimension fallbacks.
const (
	NoKeyID       = "no-key"
	UnknownValue  = "unknown"
	UnsetEffort   = "unset"
	hashedKeyPref = "key-"
)

// keyIDPattern is the label grammar; imported key ids must match it.
var keyIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

// ValidKeyID reports whether id follows the label grammar.
func ValidKeyID(id string) bool { return keyIDPattern.MatchString(id) }

// Counters holds the additive counters of one (bucket, dims) cell.
type Counters struct {
	Requests           int64
	Failed             int64
	InputTokens        int64
	CacheReadTokens    int64
	CacheWriteTokens   int64
	OutputTokens       int64
	ReasoningTokens    int64
	UnclassifiedTokens int64
	TotalTokens        int64
}

const counterFields = 9

func (c *Counters) fields() [counterFields]*int64 {
	return [counterFields]*int64{&c.Requests, &c.Failed, &c.InputTokens, &c.CacheReadTokens, &c.CacheWriteTokens,
		&c.OutputTokens, &c.ReasoningTokens, &c.UnclassifiedTokens, &c.TotalTokens}
}

// Add adds o to c.
func (c *Counters) Add(o Counters) {
	dst, src := c.fields(), o.fields()
	for i := range dst {
		*dst[i] += *src[i]
	}
}

// Dims identifies a counter cell within a bucket.
type Dims struct {
	KeyID, Model, Provider, Effort string
}

// Event is one usage record in the shape shared by live ingestion and the backfill importer.
// Both paths fill it and hand it to normalizeEvent, so they cannot drift apart.
type Event struct {
	TS           time.Time
	KeyID        string
	Model        string
	Provider     string
	ExecutorType string
	Effort       string
	Failed       bool
	Detail       coreusage.Detail
}

// normalizeEvent applies the dimension fallbacks and the canonical token breakdown.
// An invalid breakdown yields zero tokens; the request is still counted.
func normalizeEvent(ev Event) (Dims, Counters) {
	dims := Dims{
		KeyID:    strings.TrimSpace(ev.KeyID),
		Model:    strings.TrimSpace(ev.Model),
		Provider: strings.TrimSpace(ev.Provider),
		Effort:   strings.ToLower(strings.TrimSpace(ev.Effort)),
	}
	if dims.KeyID == "" {
		dims.KeyID = NoKeyID
	}
	if dims.Model == "" {
		dims.Model = UnknownValue
	}
	if dims.Provider == "" {
		dims.Provider = UnknownValue
	}
	if dims.Effort == "" {
		dims.Effort = UnsetEffort
	}
	executor := strings.TrimSpace(ev.ExecutorType)
	if executor == "" {
		executor = UnknownValue
	}
	c := Counters{Requests: 1}
	if ev.Failed {
		c.Failed = 1
	}
	b := coreusage.EnsureTokenBreakdownForProvider(ev.Detail, dims.Provider, executor).TokenBreakdown
	if b.Valid() {
		c.InputTokens = b.Input.UncachedTokens
		c.CacheReadTokens = b.Input.CacheReadTokens
		c.CacheWriteTokens = b.Input.CacheWriteTokens
		c.OutputTokens = b.Output.TotalTokens
		c.ReasoningTokens = b.Output.ReasoningTokens
		c.UnclassifiedTokens = b.UnclassifiedTokens
		c.TotalTokens = b.TotalTokens
	}
	return dims, c
}

// HashedKeyID returns the stored id of a client key: "key-" + the first 8 hex digits of its sha256.
func HashedKeyID(apiKey string) string {
	sum := sha256.Sum256([]byte(apiKey))
	return hashedKeyPref + hex.EncodeToString(sum[:4])
}

// keyIDFor maps a client key to its stored id. It never returns the key itself.
func keyIDFor(apiKey string) string {
	apiKey = strings.TrimSpace(apiKey)
	if apiKey == "" {
		return NoKeyID
	}
	return HashedKeyID(apiKey)
}

// eventFromRecord builds an Event from a live usage record, with the same fallbacks as the usage queue.
// A valid executor-supplied token breakdown in the record is kept by normalizeEvent.
func eventFromRecord(ctx context.Context, record coreusage.Record) Event {
	ts := record.RequestedAt
	if ts.IsZero() {
		ts = time.Now()
	}
	apiKey := strings.TrimSpace(record.APIKey)
	if apiKey == "" && ctx != nil {
		apiKey = strings.TrimSpace(coreusage.APIKeyFromContext(ctx))
	}
	effort := strings.TrimSpace(record.ReasoningEffort)
	if effort == "" && ctx != nil {
		effort = coreusage.ReasoningEffortFromContext(ctx)
	}
	return Event{
		TS:           ts,
		KeyID:        keyIDFor(apiKey),
		Model:        record.Model,
		Provider:     record.Provider,
		ExecutorType: record.ExecutorType,
		Effort:       effort,
		Failed:       record.Failed || record.Fail.StatusCode >= 400,
		Detail:       record.Detail,
	}
}
