package actioncache

import (
	"context"
	"crypto/sha256"
	"errors"
	"sync"
)

// Only digests are stored. The source hash must come from the same immutable
// snapshot the compiler uses. The actual file and the artifact are still
// validated by the normal action path.
type sourceIdentity struct {
	Tool string
	Raw  [sha256.Size]byte
}

type sourceRecord struct {
	Source     sourceIdentity
	Normalized string
}

type sourceBucket struct {
	sync.Mutex
	records [4]sourceRecord
	next    int
}

// NormalizedSource avoids re-scanning identical bytes. The 64 four-way
// buckets are allocated on demand and serialize simultaneous first reads.
// Large sources can also use the existing content-addressed discovery store.
func (s *Session) NormalizedSource(ctx context.Context, tool string, raw [sha256.Size]byte, persist bool, scan func() (string, error)) (string, error) {
	if tool == "" || scan == nil {
		return "", errors.New("invalid source normalization request")
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.release == nil {
		return "", errors.New("action cache session is closed")
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	src := sourceIdentity{tool, raw}
	index := raw[0] & 63
	v, ok := s.sources.Load(index)
	if !ok {
		v, _ = s.sources.LoadOrStore(index, new(sourceBucket))
	}
	bucket := v.(*sourceBucket)
	bucket.Lock()
	defer bucket.Unlock()
	if err := ctx.Err(); err != nil {
		return "", err
	}
	for _, r := range bucket.records {
		if r.Source == src {
			return r.Normalized, nil
		}
	}
	var r sourceRecord
	var mapping actionMapping
	var key string
	if persist {
		key = fingerprint("source-normalization/v1", src)
	}
	if !persist || !readJSON(s.discoveryPath(key), &mapping) || mapping.Key != key ||
		!validDigest(mapping.Manifest) || !s.readObject(mapping.Manifest, &r) ||
		r.Source != src || !validDigest(digestPrefix+r.Normalized) {
		digest, err := scan()
		if err != nil {
			return "", err
		}
		if err = ctx.Err(); err != nil {
			return "", err
		}
		if !validDigest(digestPrefix + digest) {
			return "", errors.New("invalid normalized source digest")
		}
		r = sourceRecord{Source: src, Normalized: digest}
		if persist {
			// This is only an optional hint. A failed write costs a later scan,
			// never a skipped input check or a failed publication of the action.
			if id, err := s.writeObject(r); err == nil {
				_ = writeJSON(s.discoveryPath(key), actionMapping{Key: key, Manifest: id})
			}
		}
	}
	bucket.records[bucket.next] = r
	bucket.next = (bucket.next + 1) % len(bucket.records)
	return r.Normalized, nil
}
