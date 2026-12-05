package dedup

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"sort"

	"github.com/tinkerologie/vault/internal/storage"
)

// maxStoredChunkLen bounds the largest on-disk chunk record VerifyChunks will
// allocate a buffer for (flags + maxChunkPlaintext + AEAD tag). Rejecting
// corrupt index lengths above this bound prevents OOM or integer overflow.
const maxStoredChunkLen = 1 + maxChunkPlaintext + chunkTagSize

// VerifyOptions configures Repo.VerifyChunks.
type VerifyOptions struct {
	// FailFast stops verification on the first missing, unreadable, or corrupt
	// chunk and returns that error. When false, VerifyChunks collects all
	// per-chunk failures via OnFailure and returns nil unless a repository-wide
	// error (such as index query failure or context cancellation) occurs.
	FailFast bool

	// OnPlan is invoked once after target chunks are deduplicated and located
	// (with total unique target chunks and total located stored bytes).
	OnPlan func(totalChunks int64, totalStoredBytes int64)

	// OnChunkVerified is invoked as each chunk passes AEAD authentication and
	// ChunkID verification.
	OnChunkVerified func(id ID, plaintextBytes int64, storedBytes int64)

	// OnFailure is invoked when a chunk fails location, read, AEAD, or ChunkID
	// checks.
	OnFailure func(id ID, err error)
}

// VerifySummary summarizes a VerifyChunks pass.
type VerifySummary struct {
	ChunksChecked  int
	ChunksFailed   int
	PacksRead      int
	PlaintextBytes int64
	StoredBytes    int64
}

// VerifyChunks verifies the integrity of target chunk IDs by batch-locating
// them in the index, grouping them by pack path sorted by byte offset, and
// streaming each referenced pack once sequentially via Adapter.Read.
func (r *Repo) VerifyChunks(ctx context.Context, ids []ID, opts VerifyOptions) (VerifySummary, error) {
	var summary VerifySummary
	if err := ctx.Err(); err != nil {
		return summary, err
	}
	if len(ids) == 0 {
		if opts.OnPlan != nil {
			opts.OnPlan(0, 0)
		}
		return summary, nil
	}

	seen := make(map[ID]struct{}, len(ids))
	uniqueIDs := make([]ID, 0, len(ids))
	for _, id := range ids {
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		uniqueIDs = append(uniqueIDs, id)
	}

	locs, err := r.idx.LocateBatch(ctx, uniqueIDs)
	if err != nil {
		return summary, err
	}

	byPack := make(map[string][]ChunkLocation)
	var totalStoredBytes int64
	for _, id := range uniqueIDs {
		loc, ok := locs[id]
		if !ok {
			summary.ChunksFailed++
			missErr := fmt.Errorf("dedup: locate chunk %x: %w", id[:8], sql.ErrNoRows)
			if opts.OnFailure != nil {
				opts.OnFailure(id, missErr)
			}
			if opts.FailFast {
				return summary, missErr
			}
			continue
		}
		if loc.Offset < 0 || loc.Length < minStoredChunkLen || loc.Length > maxStoredChunkLen {
			summary.ChunksFailed++
			boundsErr := fmt.Errorf("dedup: invalid chunk location for %x (pack=%s offset=%d length=%d)", id[:8], loc.PackPath, loc.Offset, loc.Length)
			if opts.OnFailure != nil {
				opts.OnFailure(id, boundsErr)
			}
			if opts.FailFast {
				return summary, boundsErr
			}
			continue
		}
		totalStoredBytes += loc.Length
		byPack[loc.PackPath] = append(byPack[loc.PackPath], loc)
	}

	if opts.OnPlan != nil {
		opts.OnPlan(int64(len(uniqueIDs)), totalStoredBytes)
	}

	packPaths := make([]string, 0, len(byPack))
	for p := range byPack {
		packPaths = append(packPaths, p)
	}
	sort.Strings(packPaths)

	for _, packPath := range packPaths {
		if err := ctx.Err(); err != nil {
			return summary, err
		}
		chunks := byPack[packPath]
		sort.Slice(chunks, func(i, j int) bool {
			if chunks[i].Offset != chunks[j].Offset {
				return chunks[i].Offset < chunks[j].Offset
			}
			return bytes.Compare(chunks[i].ID[:], chunks[j].ID[:]) < 0
		})
		if err := r.verifyPack(ctx, packPath, chunks, opts, &summary); err != nil {
			return summary, err
		}
	}

	return summary, nil
}

func (r *Repo) verifyPack(ctx context.Context, packPath string, chunks []ChunkLocation, opts VerifyOptions, summary *VerifySummary) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	rc, err := storage.ReadContext(ctx, r.adapter, packPath)
	if err != nil && ctx.Err() != nil {
		// Stopped, not damaged: the chunks in this pack were never checked.
		return ctx.Err()
	}
	if err != nil {
		readErr := fmt.Errorf("dedup: read pack %s: %w", packPath, err)
		if opts.FailFast {
			summary.ChunksFailed++
			if opts.OnFailure != nil {
				opts.OnFailure(chunks[0].ID, readErr)
			}
			return readErr
		}
		for _, c := range chunks {
			summary.ChunksFailed++
			if opts.OnFailure != nil {
				opts.OnFailure(c.ID, readErr)
			}
		}
		return nil
	}
	defer rc.Close()

	summary.PacksRead++
	var pos int64

	for i, c := range chunks {
		if err := ctx.Err(); err != nil {
			return err
		}
		if c.Offset < pos {
			ovErr := fmt.Errorf("dedup: overlapping chunk offset %d < cursor %d in %s", c.Offset, pos, packPath)
			summary.ChunksFailed++
			if opts.OnFailure != nil {
				opts.OnFailure(c.ID, ovErr)
			}
			if opts.FailFast {
				return ovErr
			}
			continue
		}
		if gap := c.Offset - pos; gap > 0 {
			discarded, dErr := discardWithCtx(ctx, rc, gap)
			pos += discarded
			if dErr != nil {
				if ctxErr := ctx.Err(); ctxErr != nil {
					return ctxErr
				}
				skipErr := fmt.Errorf("dedup: read pack %s gap to %d: %w", packPath, c.Offset, dErr)
				return failPackTail(chunks[i:], skipErr, opts, summary)
			}
		}

		plaintextLen, bytesRead, streamBroken, cErr := r.readAndVerifyPackChunk(rc, c)
		pos += bytesRead
		r.sessionRead.Add(bytesRead)
		if cErr != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return ctxErr
			}
			if streamBroken {
				return failPackTail(chunks[i:], cErr, opts, summary)
			}
			summary.ChunksFailed++
			if opts.OnFailure != nil {
				opts.OnFailure(c.ID, cErr)
			}
			if opts.FailFast {
				return cErr
			}
			continue
		}

		summary.ChunksChecked++
		summary.PlaintextBytes += plaintextLen
		summary.StoredBytes += c.Length
		if opts.OnChunkVerified != nil {
			opts.OnChunkVerified(c.ID, plaintextLen, c.Length)
		}
	}

	return nil
}

// failPackTail records a stream-breaking pack error against the current chunk
// (in FailFast mode) or all remaining unread chunks in the pack (in collect-all mode).
func failPackTail(remaining []ChunkLocation, err error, opts VerifyOptions, summary *VerifySummary) error {
	if opts.FailFast {
		summary.ChunksFailed++
		if opts.OnFailure != nil {
			opts.OnFailure(remaining[0].ID, err)
		}
		return err
	}
	for _, rem := range remaining {
		summary.ChunksFailed++
		if opts.OnFailure != nil {
			opts.OnFailure(rem.ID, err)
		}
	}
	return nil
}

// readAndVerifyPackChunk reads c.Length bytes from the pack stream, verifies
// the AEAD tag via DecryptChunk, and checks the recomputed ChunkID.
// streamBroken is true only when the underlying stream failed before c.Length
// bytes were consumed (leaving the pack stream misaligned for subsequent chunks).
func (r *Repo) readAndVerifyPackChunk(rc io.Reader, c ChunkLocation) (plaintextLen int64, bytesRead int64, streamBroken bool, err error) {
	length := int(c.Length)
	var buf []byte
	if length <= chunkScratchSize {
		pooled := chunkScratch.Get()
		defer chunkScratch.PutUsed(pooled, length)
		buf = (*pooled)[:length]
	} else {
		buf = make([]byte, length)
	}

	n, readErr := io.ReadFull(rc, buf)
	if readErr != nil {
		return 0, int64(n), true, fmt.Errorf("dedup: read chunk %x from %s: %w", c.ID[:8], c.PackPath, readErr)
	}
	// flags := buf[0] — bit0 reserved for compression; ignored in v1.
	plaintext, decErr := DecryptChunk(r.master, c.ID, buf[1:n])
	if decErr != nil {
		return 0, int64(n), false, decErr
	}
	if got := r.ChunkID(plaintext); got != c.ID {
		return 0, int64(n), false, fmt.Errorf("dedup: chunk id mismatch: want %x got %x", c.ID[:8], got[:8])
	}
	return int64(len(plaintext)), int64(n), false, nil
}

func discardWithCtx(ctx context.Context, r io.Reader, n int64) (int64, error) {
	var buf [32 * 1024]byte
	var total int64
	for total < n {
		if err := ctx.Err(); err != nil {
			return total, err
		}
		step := int64(len(buf))
		if rem := n - total; rem < step {
			step = rem
		}
		nr, err := r.Read(buf[:step])
		if nr > 0 {
			total += int64(nr)
		}
		if err != nil {
			if errors.Is(err, io.EOF) && total == n {
				return total, nil
			}
			if errors.Is(err, io.EOF) {
				return total, io.ErrUnexpectedEOF
			}
			return total, err
		}
	}
	return total, nil
}
