package engine

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	imagetypes "github.com/moby/moby/api/types/image"
	"github.com/moby/moby/client"

	"github.com/tinkerologie/vault/internal/dedup"
)

const localImageID = "sha256:local"

// localImageHost is a Docker host with a container of an image built on it.
func localImageHost(t *testing.T) (*imageRegistry, *[]string) {
	t.Helper()
	withTestTemplatesDir(t)
	c := testContainerWithVolume(t, "own:dev", localImageID)
	r := newImageRegistry()
	r.tags["own:dev"] = localImageID
	r.containerInspect = func(context.Context, string) (client.ContainerInspectResult, error) {
		return client.ContainerInspectResult{Container: c}, nil
	}
	saved := &[]string{}
	r.imageSave = func(_ context.Context, images []string) (client.ImageSaveResult, error) {
		*saved = append(*saved, images...)
		return io.NopCloser(strings.NewReader("archive of " + localImageID)), nil
	}
	return r, saved
}

func backUpLocalImage(t *testing.T, r *imageRegistry, repo *dedup.Repo, parent *dedup.Manifest, progress ProgressFunc) (dedup.ID, dedup.Manifest) {
	t.Helper()
	item := BackupItem{Name: "web", Type: "container", Settings: map[string]any{"no_stop": true}}
	id, err := (&ContainerHandler{cli: r}).BackupChunked(t.Context(), item, repo, parent, progress)
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.Flush(); err != nil {
		t.Fatal(err)
	}
	m, err := repo.GetManifest(id)
	if err != nil {
		t.Fatal(err)
	}
	return id, m
}

func storedImage(t *testing.T, repo ContainerRestoreRepository, m dedup.Manifest) string {
	t.Helper()
	body, err := io.ReadAll(&chunkSequence{repo: repo, chunks: m.Files[containerImageKey].Chunks})
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}

func TestChunkedBackupStoresAnImageWithoutADigest(t *testing.T) {
	r, saved := localImageHost(t)
	repo := newChunkTestRepo(t)
	_, first := backUpLocalImage(t, r, repo, nil, noopProgress)
	if got := storedImage(t, repo, first); got != "archive of "+localImageID || first.Files[containerImageKey].Size != int64(len(got)) {
		t.Fatalf("stored %q, entry %+v", got, first.Files[containerImageKey])
	}
	if len(*saved) != 1 || (*saved)[0] != "own:dev" {
		t.Fatalf("saved %v, want the name of the image", *saved)
	}

	_, second := backUpLocalImage(t, r, repo, &first, nil)
	if len(*saved) != 1 || storedImage(t, repo, second) != "archive of "+localImageID {
		t.Errorf("an unchanged image was saved again: %v", *saved)
	}

	// A new build has the tag, and the container still runs the old image.
	r.tags["own:dev"], r.tags["other"] = "sha256:newer", localImageID
	backUpLocalImage(t, r, repo, nil, nil)
	if len(*saved) != 2 || (*saved)[1] != localImageID {
		t.Errorf("saved %v, want the image that the container runs", *saved)
	}

	r.tags["own@"+pinDigest] = localImageID
	_, pinned := backUpLocalImage(t, r, repo, &first, nil)
	if hasChunkedImage(pinned) || len(*saved) != 2 {
		t.Errorf("an image that can be pulled was stored: %v", *saved)
	}
}

func TestChunkedBackupGoesOnWithoutTheImage(t *testing.T) {
	for name, save := range map[string]func(context.Context, []string) (client.ImageSaveResult, error){
		"refused": func(context.Context, []string) (client.ImageSaveResult, error) { return nil, errFake458 },
		"broken off": func(context.Context, []string) (client.ImageSaveResult, error) {
			return io.NopCloser(io.MultiReader(strings.NewReader("half"), iotest.ErrReader(errFake458))), nil
		},
	} {
		t.Run(name, func(t *testing.T) {
			r, _ := localImageHost(t)
			r.imageSave = save
			var said []string
			_, m := backUpLocalImage(t, r, newChunkTestRepo(t), nil, func(_ string, _ int, text string) { said = append(said, text) })
			if hasChunkedImage(m) {
				t.Error("an incomplete image was stored")
			}
			if _, ok := m.Files[containerVolPrefix+"/data"]; !ok {
				t.Error("the volume is missing")
			}
			if !strings.Contains(strings.Join(said, "\n"), "Warning: image own:dev is not in this backup") {
				t.Errorf("no warning in %q", said)
			}
		})
	}

	t.Run("cancelled", func(t *testing.T) {
		r, _ := localImageHost(t)
		ctx, cancel := context.WithCancel(t.Context())
		r.imageSave = func(context.Context, []string) (client.ImageSaveResult, error) {
			cancel()
			return nil, errFake458
		}
		_, err := (&ContainerHandler{cli: r}).BackupChunked(ctx, BackupItem{Name: "web", Settings: map[string]any{"no_stop": true}}, newChunkTestRepo(t), nil, nil)
		if !errors.Is(err, context.Canceled) {
			t.Errorf("err = %v, want cancelled", err)
		}
	})
}

func TestChunkedRestoreLoadsTheStoredImage(t *testing.T) {
	source, _ := localImageHost(t)
	repo := newChunkTestRepo(t)
	id, m := backUpLocalImage(t, source, repo, nil, nil)

	// restore runs the backup on another host. loads is the image that the archive
	// brings, by its name and ID.
	restore := func(t *testing.T, r *imageRegistry, loads map[string]string, createErr error) (created string, loadedBody string, err error) {
		t.Helper()
		r.imageLoad = func(_ context.Context, body io.Reader) (client.ImageLoadResult, error) {
			data, err := io.ReadAll(body)
			loadedBody = string(data)
			for name, image := range loads {
				r.tags[name] = image
			}
			var said strings.Builder
			for name := range loads {
				fmt.Fprintf(&said, "{\"stream\":\"Loaded image: %s\\n\"}\n", name)
			}
			return io.NopCloser(strings.NewReader(said.String())), err
		}
		r.containerCreate = func(_ context.Context, o client.ContainerCreateOptions) (client.ContainerCreateResult, error) {
			created = r.tags[o.Config.Image]
			return client.ContainerCreateResult{ID: "c1"}, createErr
		}
		r.containerStart = func(context.Context, string) (client.ContainerStartResult, error) {
			return client.ContainerStartResult{}, nil
		}
		ctx := WithRestoreTrust(t.Context(), RestoreTrust{ArtifactTrusted: true})
		err = (&ContainerHandler{cli: r}).RestoreChunked(ctx, BackupItem{Name: "web"}, repo, id, "", noopProgress)
		return created, loadedBody, err
	}

	t.Run("image is gone", func(t *testing.T) {
		r := newImageRegistry()
		created, body, err := restore(t, r, map[string]string{"own:dev": localImageID}, nil)
		if err != nil || created != localImageID || body != "archive of "+localImageID || len(r.pulled) != 0 {
			t.Fatalf("created with %q from %q, pulled %v, err %v", created, body, r.pulled, err)
		}
	})
	t.Run("archive has only the ID", func(t *testing.T) {
		r := newImageRegistry()
		created, _, err := restore(t, r, map[string]string{"untagged": localImageID}, nil)
		if err != nil || created != localImageID {
			t.Fatalf("created with %q, err %v", created, err)
		}
	})
	t.Run("image is here under another name", func(t *testing.T) {
		r := newImageRegistry()
		r.tags["own:old"], r.tags["own:dev"] = localImageID, "sha256:newer"
		created, body, err := restore(t, r, nil, nil)
		if err != nil || created != localImageID || body != "" {
			t.Fatalf("created with %q, loaded %q, err %v", created, body, err)
		}
	})
	t.Run("failed restore puts the tag back", func(t *testing.T) {
		r := newImageRegistry()
		r.tags["own:dev"] = "sha256:newer"
		created, _, err := restore(t, r, map[string]string{"own:dev": localImageID}, errFake458)
		if err == nil || created != localImageID || r.tags["own:dev"] != "sha256:newer" {
			t.Fatalf("created with %q, tag on %q, err %v", created, r.tags["own:dev"], err)
		}
	})
	t.Run("failed check after the load puts the tag back", func(t *testing.T) {
		r := newImageRegistry()
		r.tags["own:dev"] = "sha256:newer"
		r.imageLoad = func(context.Context, io.Reader) (client.ImageLoadResult, error) {
			r.tags["own:dev"] = localImageID
			return io.NopCloser(strings.NewReader(`{"error":"disk full"}`)), nil
		}
		var inspect restoreInspect
		inspect.ImageID, inspect.Config.Image = localImageID, "own:dev"
		_, _, err := (&ContainerHandler{cli: r}).loadChunkedImage(t.Context(), BackupItem{Name: "web"}, repo, m, inspect, nil)
		if err == nil || r.tags["own:dev"] != "sha256:newer" {
			t.Fatalf("tag on %q, err %v", r.tags["own:dev"], err)
		}
	})
	t.Run("another image store gives it another ID", func(t *testing.T) {
		r := newImageRegistry()
		for i := range 2 { // the second time the tag already names it
			created, _, err := restore(t, r, map[string]string{"own:dev": "sha256:converted"}, nil)
			if err != nil || created != "sha256:converted" {
				t.Fatalf("restore %d: created with %q, err %v", i+1, created, err)
			}
		}
	})
	t.Run("another image in the archive", func(t *testing.T) {
		r := newImageRegistry()
		r.tagErr = errFake458
		created, _, err := restore(t, r, nil, nil)
		if err == nil || created != "" {
			t.Fatalf("created with %q, err %v", created, err)
		}
	})

	handler := func(r *imageRegistry) *ContainerHandler { return &ContainerHandler{cli: r} }
	inspect := restoreInspect{ImageID: localImageID}
	inspect.Config.Image = "own:dev"
	load := func(r *imageRegistry, m dedup.Manifest) error {
		_, _, err := handler(r).loadChunkedImage(t.Context(), BackupItem{Name: "web"}, repo, m, inspect, nil)
		return err
	}
	t.Run("Docker refuses", func(t *testing.T) {
		r := newImageRegistry()
		if err := load(r, m); err == nil || !strings.Contains(err.Error(), "loading the image from the backup") {
			t.Errorf("err = %v", err)
		}
		r.imageLoad = func(context.Context, io.Reader) (client.ImageLoadResult, error) {
			return io.NopCloser(strings.NewReader(`{"error":"bad archive"}`)), nil
		}
		if err := load(r, m); err == nil || !strings.Contains(err.Error(), "rejected by Docker") {
			t.Errorf("err = %v", err)
		}
	})
	t.Run("missing chunk", func(t *testing.T) {
		r := newImageRegistry()
		r.imageLoad = func(_ context.Context, body io.Reader) (client.ImageLoadResult, error) {
			_, err := io.ReadAll(body)
			return nil, err
		}
		broken := dedup.Manifest{Files: map[string]dedup.ManifestEntry{containerImageKey: {Size: 1, Chunks: []dedup.ID{{1}}}}}
		if err := load(r, broken); err == nil || !strings.Contains(err.Error(), "reading the saved image") {
			t.Errorf("err = %v", err)
		}
	})
	t.Run("Docker does not answer", func(t *testing.T) {
		r := newImageRegistry()
		base, calls := r.imageInspect, 0
		failAt := 1
		r.imageLoad = okImageLoad
		r.imageInspect = func(ctx context.Context, ref string) (client.ImageInspectResult, error) {
			if ref == "own:dev" {
				if calls++; calls == failAt {
					return client.ImageInspectResult{}, errFake458
				}
			}
			return base(ctx, ref)
		}
		if err := load(r, m); err == nil || !strings.Contains(err.Error(), "nothing was changed") {
			t.Errorf("err = %v", err)
		}
		calls, failAt = 0, 2
		if err := load(r, m); !errors.Is(err, errFake458) {
			t.Errorf("err = %v", err)
		}
	})
}

// The restore of the volumes can take long. An update that moves the tag meanwhile
// must not change the image of the container, also when another image store gave the
// loaded image another ID.
func TestStoredImageStaysUntilTheContainerIsCreated(t *testing.T) {
	source, _ := localImageHost(t)
	repo := newChunkTestRepo(t)
	id, m := backUpLocalImage(t, source, repo, nil, nil)
	for _, loadedID := range []string{localImageID, "sha256:converted"} {
		for _, reviewed := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s reviewed %v", loadedID, reviewed), func(t *testing.T) {
				r := newImageRegistry()
				r.tags["own:dev"] = "sha256:newer"
				r.imageLoad = func(context.Context, io.Reader) (client.ImageLoadResult, error) {
					r.tags["own:dev"] = loadedID
					return io.NopCloser(strings.NewReader(`{"stream":"Loaded image: own:dev\n"}`)), nil
				}
				r.containerInspect = func(context.Context, string) (client.ContainerInspectResult, error) {
					return client.ContainerInspectResult{}, cerrdefs.ErrNotFound
				}
				var created string
				r.containerCreate = func(_ context.Context, o client.ContainerCreateOptions) (client.ContainerCreateResult, error) {
					created = r.tags[o.Config.Image]
					return client.ContainerCreateResult{ID: "c1"}, nil
				}
				r.containerStart = func(context.Context, string) (client.ContainerStartResult, error) {
					return client.ContainerStartResult{}, nil
				}
				h := &ContainerHandler{cli: r}
				ctx := trustedCtrcovContext(t)
				if reviewed {
					review, err := h.ReviewChunkedRestore(ctx, BackupItem{Name: "web"}, m, repo, "", false)
					if err != nil {
						t.Fatal(err)
					}
					ctx = WithReviewedContainerRestore(ctx, review, func(string) {})
				}
				moved := false
				err := h.RestoreChunked(ctx, BackupItem{Name: "web"}, repo, id, "", func(_ string, percent int, text string) {
					if !moved && r.tags["own:dev"] == loadedID && percent > 20 {
						moved = true
						r.tags["loaded"], r.tags["own:dev"] = loadedID, "sha256:update"
					}
				})
				if err != nil || !moved || created != loadedID {
					t.Errorf("created with %q, tag moved %v, err %v", created, moved, err)
				}
			})
		}
	}
}

// A container can name its image by ID. Docker refuses an ID as a tag, and a pin to
// that ID has nothing to move.
func TestPinOfAnImageNamedByItsID(t *testing.T) {
	r := newImageRegistry()
	r.tags[localImageID] = localImageID
	r.tagErr = errors.New("refusing to create a tag with a digest reference")
	if err := pinBackupImage(t.Context(), r, localImageID, localImageID); err != nil {
		t.Error(err)
	}
}

func TestReviewedRestoreShowsTheStoredImage(t *testing.T) {
	r, _ := localImageHost(t)
	repo := newChunkTestRepo(t)
	_, m := backUpLocalImage(t, r, repo, nil, nil)
	review, err := (&ContainerHandler{cli: r}).ReviewChunkedRestore(trustedCtrcovContext(t), BackupItem{Name: "web"}, m, repo, "", false)
	if err != nil {
		t.Fatal(err)
	}
	if review.Effects.ImageFormat != ImageFormatArchive || review.Effects.ImageDigest != "" {
		t.Errorf("effects = %+v", review.Effects)
	}
}

// Docker's containerd image store lists a digest for an image that it only built.
func TestDigestOfAnImageThatWasNeverInARegistry(t *testing.T) {
	built := []imagetypes.BuildIdentity{{Ref: "x"}}
	pulled := []imagetypes.PullIdentity{{Repository: "docker.io/library/own"}}
	for name, tc := range map[string]struct {
		id   *imagetypes.Identity
		want int
	}{
		"unknown": {nil, 1}, "built": {&imagetypes.Identity{Build: built}, 0},
		"built and pushed": {&imagetypes.Identity{Build: built, Pull: pulled}, 1}, "pulled": {&imagetypes.Identity{Pull: pulled}, 1},
	} {
		img := imagetypes.InspectResponse{RepoDigests: []string{"own@" + pinDigest}, Identity: tc.id}
		if got := registryDigests(img); len(got) != tc.want {
			t.Errorf("%s: %v", name, got)
		}
	}
	if sameImageName("UPPER CASE", "own") || sameImageName("own", "UPPER CASE") || !sameImageName("own:latest", "docker.io/library/own") {
		t.Error("image names compared wrongly")
	}
}

func TestSharedCaptureSavesTheImageThatRuns(t *testing.T) {
	capture := func(t *testing.T, r *imageRegistry, settings map[string]any) string {
		t.Helper()
		dir := t.TempDir()
		settings["id"], settings["no_stop"], settings["appdata_only"] = "cid-digest", true, false
		if _, err := (&ContainerHandler{cli: r}).Backup(t.Context(), BackupItem{Name: "web", Type: "container", Compression: "none", Settings: settings}, dir, noopProgress); err != nil {
			t.Fatal(err)
		}
		meta, _ := os.ReadFile(filepath.Join(dir, "image_meta.json"))
		return string(meta)
	}
	since := func() map[string]any {
		return map[string]any{"changed_since": time.Now().Add(time.Hour).Format(time.RFC3339)}
	}
	r, saved := localImageHost(t)
	created := time.Now().Add(-time.Hour).Format(time.RFC3339Nano)
	base := r.containerInspect
	r.containerInspect = func(ctx context.Context, id string) (client.ContainerInspectResult, error) {
		res, err := base(ctx, id)
		res.Container.Created = created
		return res, err
	}

	if capture(t, r, since()); len(*saved) != 0 {
		t.Fatalf("an unchanged image was saved: %v", *saved)
	}
	missing := since()
	missing[SettingImageMissing] = true
	if capture(t, r, missing); !slices.Equal(*saved, []string{"own:dev"}) {
		t.Fatalf("saved %v, want the image that the parent does not have", *saved)
	}

	*saved = nil
	r.tags["own:dev"], r.tags["own@"+pinDigest] = "sha256:newer", localImageID
	if meta := capture(t, r, map[string]any{}); !slices.Equal(*saved, []string{"own:dev", localImageID}) || !strings.Contains(meta, pinDigest) || !strings.Contains(meta, `"own:dev"`) {
		t.Errorf("saved %v with %s, want also the image that runs", *saved, meta)
	}
	*saved = nil
	missing = since()
	missing[SettingImageMissing] = true
	if capture(t, r, missing); len(*saved) != 0 {
		t.Errorf("saved %v, but a registry has it", *saved)
	}
}

func TestStagedContainerStoresItsImage(t *testing.T) {
	const config = `{"Name":"/web","Image":"` + localImageID + `","Config":{"Image":"own:dev"}}`
	repo := newChunkTestRepo(t)
	chunk := func(t *testing.T, parent *dedup.Manifest, files map[string]string) (dedup.Manifest, error) {
		t.Helper()
		dir := t.TempDir()
		for name, body := range files {
			if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		id, err := ChunkStagedItem(t.Context(), BackupItem{Name: "web", Type: "container"}, dir, repo, parent, StagedChunkOptions{Incremental: parent != nil}, nil)
		if err != nil {
			return dedup.Manifest{}, err
		}
		if err := repo.Flush(); err != nil {
			t.Fatal(err)
		}
		m, err := repo.GetManifest(id)
		if err != nil {
			t.Fatal(err)
		}
		return m, nil
	}
	first, err := chunk(t, nil, map[string]string{"config.json": config, "image.tar": "own image", "image_meta.json": `{"image_tag":"own:dev"}`})
	if err != nil || storedImage(t, repo, first) != "own image" {
		t.Fatalf("image not stored, err %v", err)
	}
	second, err := chunk(t, &first, map[string]string{"config.json": config})
	if err != nil || storedImage(t, repo, second) != "own image" {
		t.Errorf("unchanged image not taken from the parent, err %v", err)
	}
	changed, err := chunk(t, &first, map[string]string{"config.json": strings.Replace(config, localImageID, "sha256:v2", 1), "image.tar": "own image v2"})
	if err != nil || storedImage(t, repo, changed) != "own image v2" {
		t.Errorf("changed image not stored, err %v", err)
	}
	pullable, err := chunk(t, nil, map[string]string{"config.json": config, "image.tar": "x", "image_meta.json": `{"image_tag":"own:dev","repo_digests":["own@` + pinDigest + `"]}`})
	if err != nil || hasChunkedImage(pullable) {
		t.Errorf("an image that can be pulled was stored, err %v", err)
	}
	if none, err := chunk(t, nil, map[string]string{"config.json": config}); err != nil || hasChunkedImage(none) {
		t.Errorf("image from nowhere, err %v", err)
	}
	if _, err := chunk(t, nil, map[string]string{"config.json": "{"}); err == nil {
		t.Error("a broken config.json was accepted")
	}
}
