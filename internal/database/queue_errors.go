package database

import "errors"

// ErrDownloadAlreadyQueued is returned when an ASIN already has a live queue item.
var ErrDownloadAlreadyQueued = errors.New("download already queued or active for ASIN")
