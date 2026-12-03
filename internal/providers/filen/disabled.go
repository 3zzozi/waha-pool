//go:build !filen

// Package filen is an experimental Filen adapter that is only compiled with
// `go build -tags filen` (it depends on Filen's work-in-progress SDK, which
// pulls in a large dependency tree). See docs/providers.md.
package filen

// Available reports whether this build includes the Filen adapter.
const Available = false

// BuildHint explains how to get Filen support.
const BuildHint = "this build of waha does not include the experimental Filen adapter; build with `go build -tags filen ./cmd/waha`"

// BuildHintText returns BuildHint (for callers compiled either way).
func BuildHintText() string { return BuildHint }

// TermsWarning is empty in builds without Filen support.
const TermsWarning = ""
