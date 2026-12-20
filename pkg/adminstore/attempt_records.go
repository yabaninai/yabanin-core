package adminstore

import "github.com/reireirei/yabanin/pkg/attemptmeta"

// MaxRequestAttempts is the largest sealed capture the store accepts.
const MaxRequestAttempts = attemptmeta.MaxRequestAttempts

// AttemptRecord is one dispatch observation of a logical request.
type AttemptRecord = attemptmeta.AttemptRecord

// AttemptCapture is the bounded record carrier for one request.
type AttemptCapture = attemptmeta.AttemptCapture
