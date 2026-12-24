package engine

import (
	"context"
	"errors"
	"fmt"
	"log"
	"path/filepath"
	"slices"
	"strings"

	mounttypes "github.com/moby/moby/api/types/mount"

	"github.com/tinkerologie/vault/internal/safepath"
)

// RestoreTrust carries what the runner knows about a restore's artifact and
// what the person starting it approved. The zero value is the safe one: an
// untrusted artifact with nothing approved.
type RestoreTrust struct {
	// ArtifactTrusted means this server made the backup itself: it was neither
	// imported nor replicated from a peer.
	ArtifactTrusted bool
	// AllowHostPrivileges approves host-level settings from an untrusted artifact.
	AllowHostPrivileges bool
	// AllowUnpinnedImage accepts the image's current tag when the backup-time
	// digest is missing or cannot be obtained.
	AllowUnpinnedImage bool
}

type restoreTrustKey struct{}
type isolatedDrillKey struct{}
type restoreScratchKey struct{}
type restoreSelectionKey struct{}

// WithRestoreSelection records the container-internal paths a selective
// restore under ctx restores, for steps (a classic chain merge) that run
// before the item's own filter.
func WithRestoreSelection(ctx context.Context, paths []string) context.Context {
	return context.WithValue(ctx, restoreSelectionKey{}, slices.Clone(paths))
}

// RestoreSelection returns the paths set by WithRestoreSelection, or nil.
func RestoreSelection(ctx context.Context) []string {
	if ctx == nil {
		return nil
	}
	v, _ := ctx.Value(restoreSelectionKey{}).([]string)
	return v
}

// WithRestoreScratch makes dir the parent of every scratch directory a
// restore under ctx creates (sidecars materialised from a deduplicated
// manifest, downloaded archives), instead of the system temp directory or
// the staging cascade. Restore Drills use it to keep everything inside the
// drill's own staging (#793, ADR 0016).
func WithRestoreScratch(ctx context.Context, dir string) context.Context {
	return context.WithValue(ctx, restoreScratchKey{}, dir)
}

// RestoreScratch returns the directory set by WithRestoreScratch, or "".
func RestoreScratch(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	v, _ := ctx.Value(restoreScratchKey{}).(string)
	return v
}

// WithIsolatedDrill marks ctx as a non-destructive isolated restore drill.
// Container restores under an isolated drill extract volumes into the isolated
// destination only and never load images or stop, remove, or recreate live
// production containers.
func WithIsolatedDrill(ctx context.Context) context.Context {
	return context.WithValue(ctx, isolatedDrillKey{}, true)
}

// IsIsolatedDrill reports whether ctx is running a non-destructive isolated
// restore drill.
func IsIsolatedDrill(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	v, _ := ctx.Value(isolatedDrillKey{}).(bool)
	return v
}

// ErrRestoreNeedsApproval marks a restore refused until a person approves it:
// host-level access from an untrusted backup, or the current image tag in place
// of a missing backup-time digest.
var ErrRestoreNeedsApproval = errors.New("restore needs approval")

// WithRestoreTrust attaches a restore's trust decision to ctx.
func WithRestoreTrust(ctx context.Context, t RestoreTrust) context.Context {
	return context.WithValue(ctx, restoreTrustKey{}, t)
}

// RestoreTrustFrom returns the trust decision on ctx, or the zero value.
func RestoreTrustFrom(ctx context.Context) RestoreTrust {
	t, _ := ctx.Value(restoreTrustKey{}).(RestoreTrust)
	return t
}

// hostDataRoot is where Unraid keeps shares and appdata; binds beneath it are
// ordinary. A variable so tests can stand in a temporary directory.
var hostDataRoot = "/mnt/"

// hostPrivileges lists the settings in a container config that reach past the
// container onto the host. Appdata binds under /mnt are ordinary and not listed.
func hostPrivileges(ri restoreInspect) []string {
	var out []string
	hc := ri.HostConfig
	if hc.Privileged {
		out = append(out, "privileged mode")
	}
	if hc.NetworkMode == "host" {
		out = append(out, "host network")
	}
	if hc.IpcMode == "host" {
		out = append(out, "host IPC")
	}
	if hc.PidMode == "host" {
		out = append(out, "host PID namespace")
	}
	for _, c := range hc.CapAdd {
		out = append(out, fmt.Sprintf("capability %q", c))
	}
	for _, d := range hc.Devices {
		out = append(out, fmt.Sprintf("device %q", d.PathOnHost))
	}
	for _, bind := range hc.Binds {
		source, _, _ := strings.Cut(bind, ":")
		if !strings.HasPrefix(source, "/") {
			continue // a named volume
		}
		out = appendHostBindPrivilege(out, source)
	}
	for _, mount := range hc.Mounts {
		if mount.Type != mounttypes.TypeBind {
			continue
		}
		out = appendHostBindPrivilege(out, mount.Source)
		if mount.BindOptions != nil {
			switch mount.BindOptions.Propagation {
			case mounttypes.PropagationShared, mounttypes.PropagationRShared:
				out = append(out, fmt.Sprintf("shared mount propagation for %q", mount.Target))
			}
		}
	}
	return out
}

func appendHostBindPrivilege(privileges []string, source string) []string {
	// Docker follows symlinks, including through a directory it may create.
	// Resolve the deepest existing ancestor before classifying the source.
	clean := filepath.Clean(source)
	resolved, err := safepath.ResolveExistingPrefix(clean)
	if err != nil || !strings.HasPrefix(clean, hostDataRoot) || !strings.HasPrefix(resolved, hostDataRoot) {
		return append(privileges, fmt.Sprintf("host path %q", clean))
	}
	return privileges
}

// enforceRestorePrivileges stops an untrusted artifact granting itself host
// access. Nothing is stripped: a container missing the privileges it was built
// for fails in confusing ways, so the restore either has approval or does not run.
func enforceRestorePrivileges(ctx context.Context, item BackupItem, ri restoreInspect) error {
	trust := RestoreTrustFrom(ctx)
	if trust.ArtifactTrusted {
		return nil
	}
	privileges := hostPrivileges(ri)
	if len(privileges) == 0 {
		return nil
	}
	summary := strings.Join(privileges, ", ")
	if trust.AllowHostPrivileges {
		log.Printf("engine: restore: %s granted approved host access from an unverified backup: %s", item.Name, summary)
		return nil
	}
	return fmt.Errorf("%w: restoring %s would grant host access from a backup this server cannot vouch for (imported or replicated): %s; nothing was changed. Review these settings, then restart the restore with \"Allow host-level access\" enabled (API: allow_host_privileges)", ErrRestoreNeedsApproval, item.Name, summary)
}

// enforceBindsAfterLinks repeats enforceRestorePrivileges once the volumes are
// restored. Docker follows links, and the first check ran before the backup's
// own links existed: one of them can now lead an ordinary bind to a host path.
func enforceBindsAfterLinks(ctx context.Context, item BackupItem, inspect restoreInspect) error {
	if enforceRestorePrivileges(ctx, item, inspect) == nil {
		return nil
	}
	return fmt.Errorf("%w: a symbolic link in the backup of %s leads one of its bind mounts to a host path. The volumes were restored, but the container was not replaced. Review the link, then restart the restore with \"Allow host-level access\" enabled (API: allow_host_privileges)", ErrRestoreNeedsApproval, item.Name)
}

func enforceStructuredBindPrivileges(ctx context.Context, item BackupItem, mounts []mounttypes.Mount) error {
	if len(mounts) == 0 {
		return nil
	}
	var resolved restoreInspect
	resolved.HostConfig.Mounts = mounts
	return enforceRestorePrivileges(ctx, item, resolved)
}

type approvalsSettledKey struct{}

// WithApprovalsSettled registers fn to be told when a restore is past the
// checks that refuse it for want of a person's approval before it changes
// anything, so a caller that cannot approve anything, such as MCP, can wait for
// that point and report a refusal instead of "started" (#601). fn may be called
// more than once.
func WithApprovalsSettled(ctx context.Context, fn func()) context.Context {
	return context.WithValue(ctx, approvalsSettledKey{}, fn)
}

// ApprovalsSettled tells the function registered on ctx, if any, that the
// restore is past those checks. One refusal can still follow, once the volumes
// are restored: enforceBindsAfterLinks. The caller must record a failure that
// comes after this call where a person sees it.
func ApprovalsSettled(ctx context.Context) {
	if fn, _ := ctx.Value(approvalsSettledKey{}).(func()); fn != nil {
		fn()
	}
}
