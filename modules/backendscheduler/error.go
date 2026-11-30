package backendscheduler

import "errors"

var (
	ErrFlushFailed = errors.New("failed to flush cache to store")
	ErrNoJobsFound = errors.New("no jobs found")
	ErrNilJob      = errors.New("nil job received")

	errWorkCacheNotLoaded = errors.New("work cache not loaded yet")
)
