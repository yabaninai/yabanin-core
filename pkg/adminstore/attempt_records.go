package adminstore

import "github.com/reireirei/yabanin/pkg/attemptmeta"

const MaxRequestAttempts = attemptmeta.MaxRequestAttempts

type AttemptRecord = attemptmeta.AttemptRecord
type AttemptCapture = attemptmeta.AttemptCapture
