package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/distribution/reference"
	"github.com/moby/moby/client"
)

// Constants for classic Digest-Only Container Backups (#665, ADR 0018).
const (
	// ContainerImageRefFile is the per-step sidecar written in place of
	// image.tar when a classic container backup proves an immutable sha256
	// repository digest for the running image.
	ContainerImageRefFile = "image_ref.json"
	// ContainerImageRefVersion is the schema version of image_ref.json.
	ContainerImageRefVersion = 1
	// ImageDispositionDigest marks an image_ref.json descriptor that omits
	// image.tar and restores by immutable repository digest.
	ImageDispositionDigest = "digest"

	// Effective classic container image formats recorded in BackupResult.Meta
	// and persisted in RestorePoint.Metadata["item_image_formats"].
	ImageFormatArchive = "archive"
	ImageFormatDigest  = "digest"

	// BackupResult.Meta keys emitted by ContainerHandler.Backup.
	MetaContainerImageFormat   = "container_image_format"
	MetaContainerImageDigest   = "container_image_digest"
	MetaContainerImageFallback = "container_image_fallback_warning"
	// MetaContainerImageRef holds the content of image_ref.json ([]byte) when the
	// capture has the image and SettingContainerImageRefToo asked for it.
	MetaContainerImageRef = "container_image_ref"

	// BackupItem.Settings keys consumed by ContainerHandler.Backup.
	SettingContainerImageDigestOnly = "container_image_digest_only"
	SettingPrevImageDigest          = "prev_image_digest"
	// SettingContainerImageRefToo asks for MetaContainerImageRef beside the image,
	// for a run whose Destinations store images in different ways.
	SettingContainerImageRefToo = "container_image_ref_too"

	// MaxContainerImageRefBytes bounds offline reads of image_ref.json so
	// corrupt or hostile storage cannot exhaust daemon memory.
	MaxContainerImageRefBytes = 64 * 1024
)

// ContainerImageRef is the versioned sidecar (`image_ref.json`) written on
// every capture in a classic Digest-Only Container Backup chain.
type ContainerImageRef struct {
	Version     int    `json:"version"`
	Disposition string `json:"disposition"`
	Image       string `json:"image"`
	Digest      string `json:"digest"`
}

// ParseCanonicalSHA256Digest validates that digestRef is a canonical OCI/Docker
// reference carrying a valid sha256 digest (64 lowercase hex characters) and
// returns its normalized canonical string (`<repo>@sha256:<64hex>`).
func ParseCanonicalSHA256Digest(digestRef string) (string, error) {
	if digestRef == "" || strings.TrimSpace(digestRef) != digestRef {
		return "", errors.New("image digest reference is empty or has surrounding whitespace")
	}
	named, err := reference.ParseNormalizedNamed(digestRef)
	if err != nil {
		return "", fmt.Errorf("invalid image digest reference %q: %w", digestRef, err)
	}
	canonical, ok := named.(reference.Canonical)
	if !ok {
		return "", fmt.Errorf("image reference %q does not include an immutable digest", digestRef)
	}
	d := canonical.Digest()
	if d.Algorithm() != "sha256" {
		return "", fmt.Errorf("image digest %q uses unsupported algorithm %q (want sha256)", digestRef, d.Algorithm())
	}
	if err := d.Validate(); err != nil {
		return "", fmt.Errorf("invalid sha256 digest in %q: %w", digestRef, err)
	}
	encoded := d.Encoded()
	if len(encoded) != 64 {
		return "", fmt.Errorf("invalid sha256 digest length in %q", digestRef)
	}
	for i := 0; i < len(encoded); i++ {
		c := encoded[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return "", fmt.Errorf("invalid hex character in sha256 digest %q", digestRef)
		}
	}
	return canonical.Name() + "@" + d.String(), nil
}

// ParseContainerImageRef strictly validates a classic image_ref.json sidecar
// offline: bounded size, schema version 1, disposition "digest", valid
// configured image reference, valid canonical sha256 digest, and proof via
// backupImageRef that the digest belongs to the configured image's repository.
func ParseContainerImageRef(data []byte) (ContainerImageRef, error) {
	if len(data) == 0 {
		return ContainerImageRef{}, errors.New("image_ref.json is empty")
	}
	if len(data) > MaxContainerImageRefBytes {
		return ContainerImageRef{}, fmt.Errorf("image_ref.json exceeds %d-byte limit", MaxContainerImageRefBytes)
	}
	var ref ContainerImageRef
	if err := json.Unmarshal(data, &ref); err != nil {
		return ContainerImageRef{}, fmt.Errorf("parsing image_ref.json: %w", err)
	}
	if ref.Version != ContainerImageRefVersion {
		return ContainerImageRef{}, fmt.Errorf("unsupported image_ref.json version %d (want %d)", ref.Version, ContainerImageRefVersion)
	}
	if ref.Disposition != ImageDispositionDigest {
		return ContainerImageRef{}, fmt.Errorf("unsupported image_ref.json disposition %q (want %q)", ref.Disposition, ImageDispositionDigest)
	}
	if ref.Image == "" || strings.TrimSpace(ref.Image) != ref.Image {
		return ContainerImageRef{}, errors.New("image_ref.json missing configured image reference")
	}
	if _, err := reference.ParseNormalizedNamed(ref.Image); err != nil {
		return ContainerImageRef{}, fmt.Errorf("invalid configured image %q in image_ref.json: %w", ref.Image, err)
	}
	canonicalDigest, err := ParseCanonicalSHA256Digest(ref.Digest)
	if err != nil {
		return ContainerImageRef{}, fmt.Errorf("image_ref.json digest: %w", err)
	}
	proven, err := backupImageRef(ref.Image, []string{canonicalDigest})
	if err != nil {
		return ContainerImageRef{}, fmt.Errorf("image_ref.json digest %q does not match configured image %q: %w", ref.Digest, ref.Image, err)
	}
	if proven != canonicalDigest {
		return ContainerImageRef{}, fmt.Errorf("image_ref.json digest %q conflicts with configured canonical image %q", canonicalDigest, proven)
	}
	ref.Digest = canonicalDigest
	return ref, nil
}

// readContainerImageRef reads and strictly validates image_ref.json from dir.
// When image_ref.json does not exist, it returns (zero, false, nil).
func readContainerImageRef(dir string) (ContainerImageRef, bool, error) {
	p := filepath.Join(dir, ContainerImageRefFile)
	f, err := os.Open(p) // #nosec G304 — dir is a vault-controlled staging directory
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return ContainerImageRef{}, false, nil
		}
		return ContainerImageRef{}, false, fmt.Errorf("opening %s: %w", ContainerImageRefFile, err)
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, MaxContainerImageRefBytes+1))
	if err != nil {
		return ContainerImageRef{}, true, fmt.Errorf("reading %s: %w", ContainerImageRefFile, err)
	}
	ref, err := ParseContainerImageRef(data)
	if err != nil {
		return ContainerImageRef{}, true, err
	}
	return ref, true, nil
}

// filterSHA256RepoDigests filters Docker RepoDigests down to entries that pass
// strict canonical sha256 validation so non-sha256 entries cannot shadow a
// valid sha256 digest during backupImageRef selection.
func filterSHA256RepoDigests(repoDigests []string) []string {
	out := make([]string, 0, len(repoDigests))
	for _, rd := range repoDigests {
		if canonical, err := ParseCanonicalSHA256Digest(rd); err == nil {
			out = append(out, canonical)
		}
	}
	return out
}

// resolveRunningImageDigest proves an immutable same-repository sha256 digest
// for the running container image (inspecting imageID rather than the mutable
// imageTag so a newly pulled tag cannot masquerade as the running image).
// Returns (canonicalDigest, "") on success or ("", humanFallbackReason) when
// digest-only capture must fall back to saving image.tar.
func resolveRunningImageDigest(ctx context.Context, cli dockerClient, imageTag, imageID string) (string, string) {
	if strings.TrimSpace(imageTag) == "" {
		return "", "container has no configured image reference; saving image archive instead"
	}
	// If the container config already specifies a canonical sha256 digest,
	// verify its syntax directly (no RepoDigests lookup needed).
	if canonical, err := ParseCanonicalSHA256Digest(imageTag); err == nil {
		return canonical, ""
	}
	inspectRef := imageID
	if inspectRef == "" {
		inspectRef = imageTag
	}
	imgInspect, err := cli.ImageInspect(ctx, inspectRef)
	if err != nil {
		return "", fmt.Sprintf("could not inspect running image for %q (%v); saving image archive instead", imageTag, err)
	}
	sha256Digests := filterSHA256RepoDigests(registryDigests(imgInspect.InspectResponse))
	digestRef, err := backupImageRef(imageTag, sha256Digests)
	if err != nil {
		return "", fmt.Sprintf("no immutable sha256 repository digest found for %q (%v); saving image archive instead", imageTag, err)
	}
	canonical, err := ParseCanonicalSHA256Digest(digestRef)
	if err != nil {
		return "", fmt.Sprintf("resolved digest for %q is not a valid sha256 reference (%v); saving image archive instead", imageTag, err)
	}
	return canonical, ""
}

// ResolveRunningImageDigest inspects a container (by stored containerID with
// fallback to containerName) and resolves its running image's immutable sha256
// repository digest. Used by both capture and pre-flight format-transition
// checks (#665, #874, #875).
func (h *ContainerHandler) ResolveRunningImageDigest(ctx context.Context, containerID, containerName string) (imageTag, digestRef, fallbackReason string, inspectOK bool) {
	if h == nil || h.cli == nil {
		return "", "", "docker client unavailable", false
	}
	var (
		inspectResult client.ContainerInspectResult
		err           error
	)
	if containerID != "" {
		inspectResult, err = h.cli.ContainerInspect(ctx, containerID, client.ContainerInspectOptions{})
	}
	if (containerID == "" || err != nil) && containerName != "" {
		inspectResult, err = h.cli.ContainerInspect(ctx, containerName, client.ContainerInspectOptions{})
	}
	if err != nil {
		return "", "", fmt.Sprintf("inspecting container %q: %v", containerName, err), false
	}
	inspect := inspectResult.Container
	if inspect.Config != nil {
		imageTag = inspect.Config.Image
	}
	digestRef, fallbackReason = resolveRunningImageDigest(ctx, h.cli, imageTag, inspect.Image)
	return imageTag, digestRef, fallbackReason, true
}

// newContainerImageRef returns the content of image_ref.json for digest.
func newContainerImageRef(imageTag, digest string) ([]byte, error) {
	raw, err := json.MarshalIndent(ContainerImageRef{
		Version: ContainerImageRefVersion, Disposition: ImageDispositionDigest, Image: imageTag, Digest: digest,
	}, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("marshalling %s: %w", ContainerImageRefFile, err)
	}
	return raw, nil
}
