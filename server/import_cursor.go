package main

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"time"

	"github.com/kdlbs/kandev/pluginsdk"
)

// Claims stay in host staging. Receipts let a resumed reader reconstruct the
// identical manifest without parsing acknowledged transcript payloads again.
type importCursor struct {
	Request    string          `json:"request"`
	Generation string          `json:"generation,omitempty"`
	Snapshot   string          `json:"snapshot"`
	Rows       []importReceipt `json:"rows,omitempty"`
}

type importReceipt struct {
	Digest string      `json:"d"`
	Counts [][2]uint64 `json:"c,omitempty"`
	Bytes  uint64      `json:"b,omitempty"`
}

var errInventoryChanged = errors.New("source inventory changed during import")

func sourceDigest(s *sourceOwnershipSource) string {
	encoded, _ := json.Marshal([]any{sourceOwnershipReaderSemantics, s.handle, s.rank, s.metadata.Status, s.metadata.Fingerprint, s.bindings, s.admittedByBinding, s.coverageByBinding, s.forceReplaceByBinding, s.priorByBinding, s.preserveOnly, s.omitUnverified})
	digest := sha256.Sum256(encoded)
	return base64.RawStdEncoding.EncodeToString(digest[:])
}

func (c *importCursor) record(s *sourceOwnershipSource, counts map[string]sourceOwnershipClaimCounts, size uint64) {
	row := importReceipt{Digest: sourceDigest(s), Bytes: size}
	if len(counts) > 0 {
		for _, b := range s.bindings {
			n := counts[b]
			row.Counts = append(row.Counts, [2]uint64{n.claims, n.chunks})
		}
	}
	c.Rows = append(c.Rows, row)
}

func (c *importCursor) restore(i int, s *sourceOwnershipSource, r *sourceOwnershipStreamResult) (map[string]sourceOwnershipClaimCounts, error) {
	row := c.Rows[i]
	if row.Digest != sourceDigest(s) || len(row.Counts) > 0 && len(row.Counts) != len(s.bindings) {
		return nil, errInventoryChanged
	}
	if err := addSourceOwnershipGenerationBytes(r, row.Bytes); err != nil {
		return nil, err
	}
	counts := make(map[string]sourceOwnershipClaimCounts, len(row.Counts))
	for j, n := range row.Counts {
		counts[s.bindings[j]] = sourceOwnershipClaimCounts{claims: n[0], chunks: n[1]}
		r.ClaimCount += n[0]
		r.ChunkCount += n[1]
	}
	return counts, nil
}

type importProgress struct {
	Stage   string `json:"stage"`
	Done    int    `json:"done"`
	Total   int    `json:"total"`
	Updated string `json:"updated_at"`
	Chunks  uint64 `json:"chunks"`
	Bytes   uint64 `json:"bytes"`
	ETA     int64  `json:"eta,omitempty"`
}

type importBatch struct {
	cursor  *importCursor
	save    func(context.Context, importProgress) error
	last    time.Time
	start   time.Time
	initial int
	stage   string
	tick    func()
}

func (b *importBatch) progress(ctx context.Context, stage string, done, total int, r sourceOwnershipStreamResult) error {
	if b == nil {
		return nil
	}
	if b.tick != nil {
		b.tick()
	}
	now := time.Now()
	if b.stage != stage {
		b.start = now
		b.initial = done
	} else if done != total && done%32 != 0 && now.Sub(b.last) < 5*time.Second {
		return nil
	}
	p := importProgress{Stage: stage, Done: done, Total: total, Updated: now.UTC().Format(time.RFC3339Nano), Chunks: r.ChunkCount, Bytes: r.GenerationSize}
	if n := done - b.initial; n >= 3 && total > done && stage == "reading" {
		p.ETA = int64(now.Sub(b.start).Seconds() * float64(total-done) / float64(n))
	}
	b.last = now
	b.stage = stage
	return b.save(ctx, p)
}

func (p *plugin) newImportBatch(state *historicalImportState) *importBatch {
	if state.Cursor == nil || state.Cursor.Snapshot != state.SnapshotID {
		state.Cursor = &importCursor{Snapshot: state.SnapshotID, Request: pluginsdk.NewUsageOwnershipRequestIDV1()}
	}
	return &importBatch{cursor: state.Cursor, save: func(ctx context.Context, progress importProgress) error {
		if progress.Stage == "reading" && progress.Done > state.CompletedSources {
			state.CompletedSources = progress.Done
			state.ReadAttempts = 0
			state.LastError = ""
		}
		state.Progress = progress
		return p.saveHistoricalImportState(ctx, state.WorkspaceID, *state)
	}}
}

// Each successful host acknowledgement or completed read renews the idle budget.
func (b *importBatch) watch(parent context.Context, timeout time.Duration) (context.Context, func()) {
	ctx, cancel := context.WithCancelCause(parent)
	timer := time.AfterFunc(timeout, func() { cancel(context.DeadlineExceeded) })
	b.tick = func() { timer.Reset(timeout) }
	return ctx, func() { timer.Stop(); cancel(nil) }
}
