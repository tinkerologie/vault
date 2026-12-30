package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"slices"

	"github.com/distribution/reference"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"

	"github.com/tinkerologie/vault/internal/dedup"
)

// containerImageKey holds the image as `docker save` writes it, only when no
// registry digest is known for it: a locally built image cannot be pulled again
// (#1133). A backup without it is restored by digest.
const containerImageKey = "__image"

// SettingImageMissing is the BackupItem.Settings key that asks a shared capture for
// the image also when it did not change, because the parent backup on a Deduplicated
// Destination does not have it. It has no effect when the image has a digest.
const SettingImageMissing = "container_image_missing"

// hasChunkedImage reports whether the backup has the image itself.
func hasChunkedImage(m dedup.Manifest) bool { return len(m.Files[containerImageKey].Chunks) > 0 }

// readErrorNoter tells an error of the source from one of the repository.
type readErrorNoter struct {
	r   io.Reader
	err error
}

func (n *readErrorNoter) Read(p []byte) (int, error) {
	count, err := n.r.Read(p)
	if err != nil && !errors.Is(err, io.EOF) {
		n.err = err
	}
	return count, err
}

// chunkLocalImage stores the image of a container in m, unless digests has one that
// a restore can pull. An image that Docker cannot save does not fail the backup of
// the data; the run log then says that the image is missing.
func (h *ContainerHandler) chunkLocalImage(ctx context.Context, name string, inspect container.InspectResponse, digests []string, repo *dedup.Repo, parent, m *dedup.Manifest, progress ProgressFunc) error {
	image := inspect.Config.Image
	if _, err := backupImageRef(image, digests); err == nil {
		return nil
	}
	note := func(text string) {
		log.Printf("engine: container %s: %s", name, text)
		if progress != nil {
			progress(name, 5, text)
		}
	}
	// `docker save` does not give the same bytes each time, so an image that did not
	// change is taken from the parent.
	if entry, ok := parentImage(repo, parent, inspect.Image); ok {
		m.Files[containerImageKey] = entry
		return nil
	}
	note(fmt.Sprintf("image %s has no registry digest: saving it in the backup", image))
	// The name is better when it is right, because it is then in the archive too.
	images := []string{image}
	if inspect.Image != "" {
		if tagged, err := h.cli.ImageInspect(ctx, image); err != nil || tagged.ID != inspect.Image {
			images = []string{inspect.Image}
		}
	}
	missing := func(err error) error {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		note(fmt.Sprintf("Warning: image %s is not in this backup, because Docker could not save it: %v. A restore needs the image on the server", image, err))
		return nil
	}
	saved, err := h.cli.ImageSave(ctx, images)
	if err != nil {
		return missing(err)
	}
	defer saved.Close()
	chunker, err := dedup.NewChunker(repo.SplitterSecret())
	if err != nil {
		return fmt.Errorf("container %s: init chunker: %w", name, err)
	}
	noted := &readErrorNoter{r: saved}
	chunks, size, err := chunkStreamIntoRepo(ctx, chunker, repo, noted)
	if noted.err != nil {
		return missing(noted.err)
	}
	if err != nil {
		return fmt.Errorf("container %s: storing the image: %w", name, err)
	}
	m.Files[containerImageKey] = dedup.ManifestEntry{Size: size, Chunks: chunks}
	return nil
}

// parentImage returns the stored image of the parent when it is imageID.
func parentImage(repo *dedup.Repo, parent *dedup.Manifest, imageID string) (dedup.ManifestEntry, bool) {
	if parent == nil || imageID == "" || !hasChunkedImage(*parent) {
		return dedup.ManifestEntry{}, false
	}
	entry := parent.Files[containerInspectKey]
	if len(entry.Chunks) == 0 {
		return dedup.ManifestEntry{}, false
	}
	body, err := repo.Get(entry.Chunks[0])
	if err != nil {
		return dedup.ManifestEntry{}, false
	}
	var saved struct{ Image string }
	if json.Unmarshal(body, &saved) != nil || saved.Image != imageID {
		return dedup.ManifestEntry{}, false
	}
	return parent.Files[containerImageKey], true
}

// chunkStagedImage is chunkLocalImage for a capture that also serves a Classic
// Destination: the image is in the staging folder, or left out because it did not
// change.
func chunkStagedImage(ctx context.Context, root *os.Root, name string, inspectBody, metaBody []byte, repo *dedup.Repo, parent, m *dedup.Manifest) error {
	var saved struct {
		Image  string
		Config struct{ Image string }
	}
	if err := json.Unmarshal(inspectBody, &saved); err != nil {
		return fmt.Errorf("staged container %q: parse config.json: %w", name, err)
	}
	var meta imageMeta
	_ = json.Unmarshal(metaBody, &meta) // without digests the image is stored
	if _, err := backupImageRef(saved.Config.Image, meta.RepoDigests); err == nil {
		return nil
	}
	if entry, ok := parentImage(repo, parent, saved.Image); ok {
		m.Files[containerImageKey] = entry
		return nil
	}
	for _, file := range []string{"image.tar", "image.tar.gz", "image.tar.zst"} {
		if _, err := root.Lstat(file); errors.Is(err, os.ErrNotExist) {
			continue
		}
		entry, err := chunkDecompressedRootFile(ctx, root, file, repo)
		if err != nil {
			return fmt.Errorf("staged container %q: storing the image: %w", name, err)
		}
		m.Files[containerImageKey] = entry
		return nil
	}
	return nil
}

// chunkSequence reads chunks one after the other.
type chunkSequence struct {
	repo   ContainerRestoreRepository
	chunks []dedup.ID
	rest   []byte
}

func (s *chunkSequence) Read(p []byte) (int, error) {
	for len(s.rest) == 0 {
		if len(s.chunks) == 0 {
			return 0, io.EOF
		}
		data, err := s.repo.Get(s.chunks[0])
		if err != nil {
			return 0, fmt.Errorf("reading the saved image: %w", err)
		}
		s.rest, s.chunks = data, s.chunks[1:]
	}
	n := copy(p, s.rest)
	s.rest = s.rest[n:]
	return n, nil
}

// loadChunkedImage gives Docker the image of the backup and lets the tag of the
// container name it. loadedID is the ID that Docker has for it, which the restore
// keeps until it creates the container. rollback puts the tag back when the restore
// fails.
func (h *ContainerHandler) loadChunkedImage(ctx context.Context, item BackupItem, repo ContainerRestoreRepository, m dedup.Manifest, inspect restoreInspect, progress ProgressFunc) (loadedID string, rollback func(error), err error) {
	image := inspect.Config.Image
	prior, err := tagTarget(ctx, h.cli, image)
	if err != nil {
		return "", nil, fmt.Errorf("container restore: %w; nothing was changed", err)
	}
	ApprovalsSettled(ctx)
	if progress != nil {
		progress(item.Name, 20, "loading the image from the backup")
	}
	tagged := prior
	rollback = func(restoreErr error) {
		if restoreErr != nil && tagged != prior {
			restoreImageTag(ctx, h.cli, image, prior, tagged)
		}
	}
	// The ID is the hash of the image, so an image with it is the right one.
	present := func() bool {
		if inspect.ImageID == "" {
			return false
		}
		_, err := h.cli.ImageInspect(ctx, inspect.ImageID)
		return err == nil
	}
	named := false
	if !present() {
		loaded, err := h.cli.ImageLoad(ctx, &chunkSequence{repo: repo, chunks: m.Files[containerImageKey].Chunks})
		if err != nil {
			return "", nil, fmt.Errorf("loading the image from the backup: %w", err)
		}
		names, loadErr := loadedImages(loaded)
		_ = loaded.Close()
		// Docker can have moved the tag also when it reports an error.
		now, tagErr := tagTarget(ctx, h.cli, image)
		if err := errors.Join(loadErr, tagErr); err != nil {
			tagged = now // "" when unknown: put the tag back without a check
			rollback(err)
			return "", nil, fmt.Errorf("loading the image from the backup: %w", err)
		}
		tagged = now
		named = slices.ContainsFunc(names, func(name string) bool { return sameImageName(name, image) })
	}
	if inspect.ImageID == "" || tagged == inspect.ImageID {
		return tagged, rollback, nil
	}
	if present() {
		// The archive had only the ID, or the image was here under another name.
		if _, err := h.cli.ImageTag(ctx, client.ImageTagOptions{Source: inspect.ImageID, Target: image}); err != nil {
			err = fmt.Errorf("the image of the backup cannot be used as %s: %w", image, err)
			rollback(err)
			return "", nil, err
		}
		tagged = inspect.ImageID
		return tagged, rollback, nil
	}
	// Another kind of image store gives the same image another ID.
	if !named {
		err := fmt.Errorf("the backup does not contain the image of the container (%s)", image)
		rollback(err)
		return "", nil, err
	}
	log.Printf("engine: container %s: Docker loaded %s as %s, and the backup has it as %s", item.Name, image, tagged, inspect.ImageID)
	return tagged, rollback, nil
}

// sameImageName reports whether two references name the same image and tag.
func sameImageName(a, b string) bool {
	x, err := reference.ParseNormalizedNamed(a)
	if err != nil {
		return false
	}
	y, err := reference.ParseNormalizedNamed(b)
	return err == nil && reference.TagNameOnly(x).String() == reference.TagNameOnly(y).String()
}

// HasContainerImage reports whether the backup of a container has the image itself.
func HasContainerImage(m dedup.Manifest) bool { return hasChunkedImage(m) }
