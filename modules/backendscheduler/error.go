package backendscheduler

import "errors"

var (
	ErrFlushFailed = errors.New("failed to flush cache to store")
	ErrNilJob      = errors.New("nil job received")
)
