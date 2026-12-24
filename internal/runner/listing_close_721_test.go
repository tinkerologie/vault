package runner

import (
	"fmt"
	"io"
	"os"
	"reflect"
	"sync"
	"testing"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/storage"
	"github.com/tinkerologie/vault/internal/ws"
)

type trackingReadCloser struct {
	io.ReadCloser
	onClose func()
	once    sync.Once
}

func (r *trackingReadCloser) Close() error {
	err := r.ReadCloser.Close()
	r.once.Do(r.onClose)
	return err
}

type trackingReadAdapter struct {
	storage.Adapter
	mu      sync.Mutex
	open    int
	peak    int
	opened  int
	closed  int
	closedC bool
}

func (a *trackingReadAdapter) Read(p string) (io.ReadCloser, error) {
	rc, err := a.Adapter.Read(p)
	if err != nil {
		return nil, err
	}
	a.mu.Lock()
	a.open++
	a.opened++
	if a.open > a.peak {
		a.peak = a.open
	}
	a.mu.Unlock()
	return &trackingReadCloser{
		ReadCloser: rc,
		onClose: func() {
			a.mu.Lock()
			a.open--
			a.closed++
			a.mu.Unlock()
		},
	}, nil
}

func (a *trackingReadAdapter) Close() error {
	a.closedC = true
	storage.CloseAdapter(a.Adapter)
	return nil
}

func TestLoadParentVolumeListingPaths_ClosesEncryptedReaders(t *testing.T) {
	t.Parallel()

	database, err := db.Open(":memory:")
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })

	const (
		itemPrefix = "chain-test/1_full/multi-vol"
		passphrase = "correct-horse-battery-staple"
		volCount   = 5 // exceeds sftpPoolSize (4) to prove readers don't accumulate
	)

	storageRoot := t.TempDir()
	baseAdapter, err := storage.NewAdapter("local", fmt.Sprintf(`{"path":%q}`, storageRoot))
	if err != nil {
		t.Fatalf("NewAdapter: %v", err)
	}
	t.Cleanup(func() { storage.CloseAdapter(baseAdapter) })

	volsJSON := "["
	want := make(map[string][]string, volCount)
	for i := range volCount {
		if i > 0 {
			volsJSON += ","
		}
		src := fmt.Sprintf("/mnt/cache/appdata/vol%d", i)
		arch := fmt.Sprintf("volume_%d.tar", i)
		volsJSON += fmt.Sprintf(`{"index":%d,"source":%q,"destination":"/data%d","backed_up":true,"archive":%q}`, i, src, i, arch)

		fileName := fmt.Sprintf("file_%d.txt", i)
		want[src] = []string{fileName}
		writeEncryptedStorageFile(t, baseAdapter, fmt.Sprintf("%s/%s.listing.json.age", itemPrefix, arch),
			fmt.Sprintf(`{"version":1,"links_marked":true,"archive":%q,"files":[{"path":%q}]}`, arch, fileName), passphrase)
	}
	volsJSON += "]"
	writeEncryptedStorageFile(t, baseAdapter, itemPrefix+"/volumes.json.age", volsJSON, passphrase)

	tracked := &trackingReadAdapter{Adapter: baseAdapter}
	r := New(database, ws.NewHub(), nil)
	parentRP := db.RestorePoint{StoragePath: "chain-test/1_full"}

	got, _ := r.loadParentVolumeListingPathsWithAdapter(tracked, &parentRP, "multi-vol", passphrase)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("loadParentVolumeListingPathsWithAdapter() = %#v, want %#v", got, want)
	}
	if tracked.opened != volCount+1 {
		t.Errorf("opened readers = %d, want %d", tracked.opened, volCount+1)
	}
	if tracked.closed != tracked.opened {
		t.Errorf("closed readers = %d, want %d", tracked.closed, tracked.opened)
	}
	if tracked.open != 0 {
		t.Errorf("open readers remaining = %d, want 0", tracked.open)
	}
	if tracked.peak > 1 {
		t.Errorf("peak concurrent open readers = %d, want <= 1", tracked.peak)
	}

	// Missing last volume listing triggers the all-or-nothing nil return and must
	// still close every reader opened up to that point.
	if err := os.Remove(fmt.Sprintf("%s/%s/volume_%d.tar.listing.json.age", storageRoot, itemPrefix, volCount-1)); err != nil {
		t.Fatalf("os.Remove: %v", err)
	}
	trackedErr := &trackingReadAdapter{Adapter: baseAdapter}
	gotErr, _ := r.loadParentVolumeListingPathsWithAdapter(trackedErr, &parentRP, "multi-vol", passphrase)
	if gotErr != nil {
		t.Fatalf("expected nil when a volume listing is missing, got %#v", gotErr)
	}
	if trackedErr.open != 0 || trackedErr.closed != trackedErr.opened {
		t.Errorf("error path leaked readers: open=%d opened=%d closed=%d", trackedErr.open, trackedErr.opened, trackedErr.closed)
	}
}
