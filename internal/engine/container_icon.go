package engine

import (
	"context"
	"encoding/xml"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/moby/moby/client"

	"github.com/tinkerologie/vault/internal/safepath"
)

// unraidIconLabel is the label Unraid's Docker Manager sets to a container's
// icon URL.
const unraidIconLabel = "net.unraid.docker.icon"

// maxTemplateBytes caps how much of a dockerMan template IconURLs reads.
const maxTemplateBytes = 1 << 20

// IconURLs maps each container's name to the remote icon URL Unraid would
// show for it: its net.unraid.docker.icon label, else the <Icon> of its
// dockerMan user template. Containers with neither, and Restore Drill
// containers, are left out. The URLs are untrusted; the icon fetcher
// validates them (#949).
func (h *ContainerHandler) IconURLs(ctx context.Context) (map[string]string, error) {
	list, err := h.cli.ContainerList(ctx, client.ContainerListOptions{All: true})
	if err != nil {
		return nil, fmt.Errorf("listing containers: %w", err)
	}
	urls := make(map[string]string, len(list.Items))
	for _, c := range list.Items {
		if len(c.Names) == 0 || IsDrillContainer(c.Names, c.Labels) {
			continue
		}
		name := strings.TrimPrefix(c.Names[0], "/")
		url := strings.TrimSpace(c.Labels[unraidIconLabel])
		if url == "" {
			url = templateIconURL(name)
		}
		if url != "" {
			urls[name] = url
		}
	}
	return urls, nil
}

// templateIconURL reads <Icon> from the container's dockerMan user
// template; "" when there is no readable template or no icon.
func templateIconURL(name string) string {
	file, err := safepath.NormalizeComponent("my-" + name + ".xml")
	if err != nil {
		return ""
	}
	root, err := os.OpenRoot(dockerTemplatesDir)
	if err != nil {
		return ""
	}
	defer func() { _ = root.Close() }()
	f, err := root.Open(file)
	if err != nil {
		return ""
	}
	defer func() { _ = f.Close() }()
	var tmpl struct {
		Icon string `xml:"Icon"`
	}
	if err := xml.NewDecoder(io.LimitReader(f, maxTemplateBytes)).Decode(&tmpl); err != nil {
		return ""
	}
	return strings.TrimSpace(tmpl.Icon)
}
