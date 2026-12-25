package frontend

import (
	"strconv"
	"strings"
	"time"

	"github.com/grafana/tempo/v3/modules/overrides"
	"github.com/grafana/tempo/v3/tempodb/backend"
	"github.com/segmentio/fasthash/fnv1a"
)

const (
	cacheKeyPrefixSearchJob       = "sj:"
	cacheKeyPrefixSearchTag       = "st:"
	cacheKeyPrefixSearchTagValues = "stv:"
	cacheKeyPrefixQueryRange      = "qr:"

	// arrayFetchCacheKeySalt is mixed into the job cache key when the array_fetch override is enabled.
	arrayFetchCacheKeySalt = 2847483659
)

func searchJobCacheKey(tenant string, queryHash uint64, start, end time.Time, meta *backend.BlockMeta, startPage, pagesToSearch int) string {
	return cacheKey(cacheKeyPrefixSearchJob, tenant, queryHash, start, end, meta, startPage, pagesToSearch)
}

func queryRangeCacheKey(tenant string, queryHash uint64, start, end time.Time, meta *backend.BlockMeta, startPage, pagesToSearch int) string {
	return cacheKey(cacheKeyPrefixQueryRange, tenant, queryHash, start, end, meta, startPage, pagesToSearch)
}

// withArrayFetchSalt mixes the array_fetch override into the query hash, because it changes the job results.
// The query hint is part of the query and already changes the hash. An uncacheable hash of 0 stays 0.
// Queriers read the override themselves, so for the time it takes a runtime config reload to reach all
// components, a job can be cached under the key of the other setting. This is accepted for an
// experimental flag.
func withArrayFetchSalt(queryHash uint64, arrayFetch bool) uint64 {
	if queryHash == 0 || !arrayFetch {
		return queryHash
	}
	return fnv1a.AddUint64(queryHash, arrayFetchCacheKeySalt)
}

// arrayFetchEnabled returns whether the array_fetch override is enabled for the tenant.
func arrayFetchEnabled(o overrides.Interface, tenantID string) bool {
	if o == nil {
		return false
	}
	b := o.ArrayFetch(tenantID)
	return b != nil && *b
}

// cacheKey returns a string that can be used as a cache key for a backend search job. if a valid key cannot be calculated
// it returns an empty string.
func cacheKey(prefix string, tenant string, queryHash uint64, start, end time.Time, meta *backend.BlockMeta, startPage, pagesToSearch int) string {
	// if the query hash is 0 we can't cache. this may occur if the user is using the old search api
	if queryHash == 0 {
		return ""
	}

	// unless the search range completely encapsulates the block range we can't cache. this is b/c different search ranges will return different results
	// for a given block unless the search range covers the entire block
	if !(start.Before(meta.StartTime) && // search start is before block start
		end.After(meta.EndTime)) { // search end is after block end
		return ""
	}

	sb := strings.Builder{}
	sb.Grow(len(prefix) +
		len(tenant) +
		1 + // :
		20 + // query hash
		1 + // :
		36 + // block id
		1 + // :
		3 + // start page
		1 + // :
		2) // 2 for pages to search
	sb.WriteString(prefix)
	sb.WriteString(tenant)
	sb.WriteString(":")
	sb.WriteString(strconv.FormatUint(queryHash, 10))
	sb.WriteString(":")
	sb.WriteString(meta.BlockID.String())
	sb.WriteString(":")
	sb.WriteString(strconv.Itoa(startPage))
	sb.WriteString(":")
	sb.WriteString(strconv.Itoa(pagesToSearch))

	return sb.String()
}
