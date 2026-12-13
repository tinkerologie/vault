package unraid

import (
	"bufio"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"
)

// UserPrefsPath is where Unraid's Docker Manager stores the Docker-tab
// container order (dynamix.docker.manager $dockerManPaths['user-prefs']).
const UserPrefsPath = "/boot/config/plugins/dockerMan/userprefs.cfg"

// AutostartPath is the Docker Manager autostart list with each container's
// post-start wait (dynamix.docker.manager $dockerManPaths['autostart-file']).
const AutostartPath = "/var/lib/docker/unraid-autostart"

// MaxAutostartWaitSeconds caps a post-start wait. Unraid itself applies no
// cap; Vault bounds it so one mistyped value cannot stall a Backup Run.
const MaxAutostartWaitSeconds = 300

// maxDockerFileBytes bounds how much of either file is read. Both hold one
// short line per container, so 1 MiB is far above any real server.
const maxDockerFileBytes = 1 << 20

// ParseUserPrefs reads userprefs.cfg and returns container name -> Docker-tab
// index. Unraid writes `<index>="<name>"` lines and reads them back with PHP
// parse_ini_file, so INI comments, blank lines and single, double or no
// quotes are accepted. When a name appears more than once the first entry
// wins, matching PHP array_search. Lines with a non-numeric key or an empty
// name are ignored.
func ParseUserPrefs(r io.Reader) (map[string]int, error) {
	prefs := make(map[string]int)
	err := scanBounded(r, func(line string) {
		key, value, ok := strings.Cut(line, "=")
		if !ok {
			return
		}
		idx, err := strconv.Atoi(strings.TrimSpace(key))
		if err != nil {
			return
		}
		name := unquoteINI(strings.TrimSpace(value))
		if name == "" {
			return
		}
		if _, seen := prefs[name]; !seen {
			prefs[name] = idx
		}
	})
	if err != nil {
		return nil, fmt.Errorf("parsing Docker container order: %w", err)
	}
	return prefs, nil
}

// ParseAutostart reads unraid-autostart and returns container name -> post-
// start wait in seconds. Each line is `name` or `name wait` (UpdateConfig.php
// writes rtrim("$container $wait")). rc.docker only waits when the value is
// an integer above zero, so anything else is recorded as 0; values above
// MaxAutostartWaitSeconds are capped.
func ParseAutostart(r io.Reader) (map[string]int, error) {
	waits := make(map[string]int)
	err := scanBounded(r, func(line string) {
		fields := strings.Fields(line) // scanBounded never passes a blank line
		wait := 0
		if len(fields) > 1 {
			if n, err := strconv.Atoi(fields[1]); err == nil && n > 0 {
				wait = min(n, MaxAutostartWaitSeconds)
			}
		}
		if _, seen := waits[fields[0]]; !seen {
			waits[fields[0]] = wait
		}
	})
	if err != nil {
		return nil, fmt.Errorf("parsing Docker autostart list: %w", err)
	}
	return waits, nil
}

// LoadUserPrefs reads and parses userprefs.cfg at path. ok is false, with no
// error, when the file does not exist: a non-Unraid host, or an operator who
// never reordered the Docker tab (or pressed Reset).
func LoadUserPrefs(path string) (prefs map[string]int, ok bool, err error) {
	f, err := os.Open(path) // #nosec G304 -- fixed Unraid path, or a test fixture
	if errors.Is(err, fs.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("opening Docker container order: %w", err)
	}
	defer f.Close()
	prefs, err = ParseUserPrefs(f)
	if err != nil {
		return nil, false, err
	}
	return prefs, true, nil
}

// LoadAutostart reads and parses unraid-autostart at path. A missing file
// means no container has autostart enabled and yields an empty map.
func LoadAutostart(path string) (map[string]int, error) {
	f, err := os.Open(path) // #nosec G304 -- fixed Unraid path, or a test fixture
	if errors.Is(err, fs.ErrNotExist) {
		return map[string]int{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("opening Docker autostart list: %w", err)
	}
	defer f.Close()
	return ParseAutostart(f)
}

// SortByDockerOrder returns names in Unraid's start order: ascending
// Docker-tab index, then names absent from prefs alphabetically. Reverse the
// result for the stop order. The input slice is not modified.
func SortByDockerOrder(names []string, prefs map[string]int) []string {
	out := slices.Clone(names)
	slices.SortStableFunc(out, func(a, b string) int { return CompareDockerOrder(a, b, prefs) })
	return out
}

// CompareDockerOrder orders two container names for Unraid's start order:
// listed names by ascending Docker-tab index, listed before unlisted, and
// otherwise by name. Equal names compare equal, so a stable sort keeps their
// relative order.
func CompareDockerOrder(a, b string, prefs map[string]int) int {
	pa, aok := prefs[a]
	pb, bok := prefs[b]
	switch {
	case aok && bok && pa != pb:
		return cmp.Compare(pa, pb)
	case aok != bok:
		if aok {
			return -1
		}
		return 1
	default:
		return strings.Compare(a, b)
	}
}

// SleepFunc waits for d or until ctx is done, returning ctx.Err() when cut
// short. Tests inject a fake so no wall-clock time passes.
type SleepFunc func(ctx context.Context, d time.Duration) error

// SleepPostStart applies an Unraid post-start wait of seconds, capped to
// MaxAutostartWaitSeconds. A non-positive wait returns at once. A nil sleep
// uses a real, context-cancellable timer.
func SleepPostStart(ctx context.Context, seconds int, sleep SleepFunc) error {
	if seconds <= 0 {
		return nil
	}
	d := time.Duration(min(seconds, MaxAutostartWaitSeconds)) * time.Second
	if sleep == nil {
		sleep = contextSleep
	}
	return sleep(ctx, d)
}

func contextSleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// scanBounded calls fn for each trimmed, non-comment line of r, failing when
// r holds more than maxDockerFileBytes.
func scanBounded(r io.Reader, fn func(line string)) error {
	limited := &io.LimitedReader{R: r, N: maxDockerFileBytes + 1}
	sc := bufio.NewScanner(limited)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || line[0] == ';' || line[0] == '#' {
			continue
		}
		fn(line)
	}
	if err := sc.Err(); err != nil {
		return err
	}
	if limited.N <= 0 {
		return fmt.Errorf("file exceeds %d bytes", maxDockerFileBytes)
	}
	return nil
}

func unquoteINI(v string) string {
	if len(v) >= 2 && (v[0] == '"' || v[0] == '\'') && v[len(v)-1] == v[0] {
		return v[1 : len(v)-1]
	}
	return v
}
