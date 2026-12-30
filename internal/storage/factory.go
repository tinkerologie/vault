package storage

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/tinkerologie/vault/internal/credentials"
	"github.com/tinkerologie/vault/internal/destsupport"
)

// Options tunes the middleware chain. Zero value = production defaults with
// verbose logging off.
type Options struct {
	// MetadataProbeLimit enables bounded metadata probes. The adapter skips
	// middleware retries and never falls back to a provider's unbounded List.
	MetadataProbeLimit   int
	MetadataProbeContext context.Context
	// MetadataProbeSplitSizes lets a bounded probe read a split file's small
	// manifest (WebDAV) to learn its logical size. Without it the size of a
	// split file is reported as unavailable.
	MetadataProbeSplitSizes bool
	VerboseLogging          bool
	DestLabel               string // human destination name for logs/metrics
	// WebDAVContext binds the operation context to WebDAV client requests.
	// Nil leaves requests subject to the usual transport timeouts.
	WebDAVContext context.Context
	// Diag, when set, receives retry and transient-error counts from the
	// retry middleware so a run log can report them (#455).
	Diag *DiagStats
}

// NewAdapter constructs a storage adapter of the requested type from the JSON
// config blob stored on the storage_destinations row. The adapter is wrapped
// in the full middleware chain: throttle (network backends only) → retry →
// metrics → logging. Signature is unchanged from prior versions.
func NewAdapter(storageType, configJSON string) (Adapter, error) {
	return NewAdapterWithOptions(storageType, configJSON, Options{})
}

// NewAdapterWithOptions is like NewAdapter but accepts an Options struct to
// control the middleware chain. Use it when you need verbose logging or a
// custom destination label for metrics/logs.
//
// The chain order from innermost to outermost is:
//
//	provider → [throttle (network only)] → retry → metrics → logging
//
// Throttle wraps the raw provider so that a throttled-then-failed write is
// re-issued cleanly from the start of the stream on retry. Metrics and logging
// sit outermost so they record the logical outcome (including all retry
// attempts) rather than each individual attempt.
func NewAdapterWithOptions(storageType, configJSON string, opts Options) (Adapter, error) {
	// A type that does not store files, such as a backup server, has its own
	// client. No feature may reach it as file storage (ADR 0023).
	if destsupport.Known(storageType) {
		if err := destsupport.Check(storageType, false, destsupport.FileStorage); err != nil {
			return nil, err
		}
	}
	// Every adapter is built here, so a sealed value can never be sent to a
	// server as if it were the password.
	if credentials.IsLocked(configJSON) {
		return nil, fmt.Errorf("storage destination: %w", credentials.ErrLocked)
	}
	// Universal optional field present on every storage type. Parsed
	// once up-front so the per-type config structs don't have to
	// duplicate the same field.
	var common struct {
		BandwidthLimitMbps int `json:"bandwidth_limit_mbps"`
	}
	_ = json.Unmarshal([]byte(configJSON), &common)

	provider, err := newRawAdapter(storageType, configJSON)
	if err != nil {
		return nil, err
	}
	if webdav, ok := provider.(*WebDAVAdapter); ok && opts.WebDAVContext != nil {
		webdav.requestContext = opts.WebDAVContext
	}

	label := opts.DestLabel
	if label == "" {
		label = storageType
	}
	if opts.MetadataProbeLimit > 0 {
		// A bounded metadata probe dispatches on the concrete provider, so
		// it sits directly on it. It skips throttle (its reads are a few
		// bounded listings and sidecars) and retry (a probe failure must
		// surface as "storage unavailable" within its deadline), but keeps
		// metrics and logging outermost like every other adapter.
		return withLogging(withMetrics(newMetadataAdapter(provider, opts), label), label, opts.VerboseLogging), nil
	}

	a := provider
	// Static throttle (innermost wrapper): no-op when limit <= 0. For
	// network destinations this protects the internet uplink (symmetric —
	// both directions share the link). For local destinations it caps ONLY
	// the disk write rate so streaming apps reading from the same array
	// keep their I/O headroom during backups (#237); restores and
	// verification reads always run at full speed.
	if storageType == "local" {
		a = WrapThrottledWriteOnly(a, common.BandwidthLimitMbps)
	} else {
		a = WrapThrottled(a, common.BandwidthLimitMbps)
	}
	if storageType != "local" {
		// Adaptive throttle (issue #237): consults the runtime-tunable
		// global limiter per read; a pure pass-through while disabled.
		// Network-only — its control signal is NIC traffic, which local
		// disk backups never touch.
		a = wrapAutoThrottled(a)
	}
	// retry wraps throttle so a throttled-then-failed attempt is re-issued.
	a = withRetry(a, DefaultRetryPolicy, opts.Diag)
	// metrics + logging outermost record the logical op and final outcome.
	a = withMetrics(a, label)
	a = withLogging(a, label, opts.VerboseLogging)
	return a, nil
}

// ValidateConfig checks a config as NewAdapter would, without connecting. Secrets
// this server's vault.key cannot open are accepted, so an edit to other fields of
// a locked destination can still be saved.
func ValidateConfig(storageType, configJSON string) error {
	adapter, err := NewAdapter(storageType, credentials.LockedForValidation(configJSON))
	if err != nil {
		return err
	}
	CloseAdapter(adapter)
	return nil
}

// newRawAdapter is the original type-dispatched factory, kept here so the
// throttled-wrap step in NewAdapter is the only public entry point.
func newRawAdapter(storageType, configJSON string) (Adapter, error) {
	switch storageType {
	case "local":
		var cfg struct {
			Path string `json:"path"`
		}
		if err := json.Unmarshal([]byte(configJSON), &cfg); err != nil {
			return nil, fmt.Errorf("parse local config: %w", err)
		}
		// Reject an unsafe root here, before the middleware chain, so every
		// caller (API, runner, replication) fails closed on it (#514).
		return NewValidatedLocalAdapter(cfg.Path)
	case "sftp":
		var cfg SFTPConfig
		if err := json.Unmarshal([]byte(configJSON), &cfg); err != nil {
			return nil, fmt.Errorf("parse sftp config: %w", err)
		}
		return NewSFTPAdapter(cfg)
	case "smb":
		var cfg SMBConfig
		if err := json.Unmarshal([]byte(configJSON), &cfg); err != nil {
			return nil, fmt.Errorf("parse smb config: %w", err)
		}
		return NewSMBAdapter(cfg)
	case "nfs":
		var cfg NFSConfig
		if err := json.Unmarshal([]byte(configJSON), &cfg); err != nil {
			return nil, fmt.Errorf("parse nfs config: %w", err)
		}
		return NewNFSAdapter(cfg)
	case "webdav":
		var cfg WebDAVConfig
		if err := json.Unmarshal([]byte(configJSON), &cfg); err != nil {
			return nil, fmt.Errorf("parse webdav config: %w", err)
		}
		return NewWebDAVAdapter(cfg)
	case "s3":
		var cfg S3Config
		if err := json.Unmarshal([]byte(configJSON), &cfg); err != nil {
			return nil, fmt.Errorf("parse s3 config: %w", err)
		}
		return NewS3Adapter(cfg)
	case "gdrive":
		var cfg GDriveConfig
		if err := json.Unmarshal([]byte(configJSON), &cfg); err != nil {
			return nil, fmt.Errorf("parse gdrive config: %w", err)
		}
		return NewGDriveAdapter(cfg)
	default:
		return nil, fmt.Errorf("unknown storage type: %s", storageType)
	}
}
