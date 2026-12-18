package messages

import (
	"context"
	"time"
)

// NewStateCacheForTest exposes newCache to the external test package.
var NewStateCacheForTest = newCache

// NewCountCacheForTest exposes newCountCache to the external test package.
var NewCountCacheForTest = newCountCache

// NewMetricsForTest exposes newMetrics to the external test package. The
// counters register on the default Prometheus registry, so a test binary
// must build the value exactly once and share it between services.
var NewMetricsForTest = newMetrics

// NewHashingWorkerForTest exposes newHashingWorker to the external test package.
var NewHashingWorkerForTest = newHashingWorker

// StateCacheKeyForTest exposes the state cache key layout to the external test package.
var StateCacheKeyForTest = stateCacheKey

// CountCacheKeyVersionForTest exposes the list-total cache key namespace to the external test package.
const CountCacheKeyVersionForTest = countCacheKeyVersion

// CountCacheKeyForTest exposes the storage key Count uses for this filter to the external test package.
func (f *SelectFilter) CountCacheKeyForTest() string {
	return countCacheKey(f.hash())
}

// HashCandidateForTest is the exported view of one external-hash candidate.
type HashCandidateForTest struct {
	ID   uint64
	Keys []string
}

// ListHashCandidatesForTest exposes Repository.listExternalHashCandidates
// to the external test package.
func (r *Repository) ListHashCandidatesForTest(
	ctx context.Context,
	ids []uint64,
) ([]HashCandidateForTest, error) {
	candidates, _, err := r.listExternalHashCandidates(ctx, ids)
	if err != nil {
		return nil, err
	}

	result := make([]HashCandidateForTest, len(candidates))
	for i, candidate := range candidates {
		result[i] = HashCandidateForTest{ID: candidate.id, Keys: candidate.keys}
	}
	return result, nil
}

// StorageKeysForTest is the exported view of one aged row's external keys
// and the state the row had when the scan ran.
type StorageKeysForTest struct {
	ID    uint64
	ExtID string
	State string
	Keys  []string
}

// UnparsableContentForTest is the exported view of one marked row whose
// content could not be parsed.
type UnparsableContentForTest struct {
	ID    uint64
	ExtID string
}

// StorageKeysBeforeForTest exposes Repository.storageKeysBefore to the
// external test package.
func (r *Repository) StorageKeysBeforeForTest(
	ctx context.Context,
	until time.Time,
) ([]StorageKeysForTest, []UnparsableContentForTest, error) {
	byRow, unparsable, err := r.storageKeysBefore(ctx, until)
	if err != nil {
		return nil, nil, err
	}

	rows := make([]StorageKeysForTest, len(byRow))
	for i, row := range byRow {
		rows[i] = StorageKeysForTest{
			ID:    row.id,
			ExtID: row.extID,
			State: string(row.state),
			Keys:  row.keys,
		}
	}

	bad := make([]UnparsableContentForTest, len(unparsable))
	for i, row := range unparsable {
		bad[i] = UnparsableContentForTest{ID: row.id, ExtID: row.extID}
	}
	return rows, bad, nil
}
