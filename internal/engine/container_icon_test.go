package engine

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	containertypes "github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"
)

// IconURLs reports each container's remote icon URL: the
// net.unraid.docker.icon label first, else the dockerMan user template's
// <Icon> (#949).
func TestContainerIconURLs(t *testing.T) {
	dir := t.TempDir()
	orig := dockerTemplatesDir
	dockerTemplatesDir = dir
	t.Cleanup(func() { dockerTemplatesDir = orig })
	write := func(name, body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("my-sonarr.xml", `<?xml version="1.0"?><Container version="2"><Name>sonarr</Name><Icon> https://example.com/sonarr-icon.png </Icon></Container>`)
	write("my-labelled.xml", `<Container><Icon>https://example.com/template.png</Icon></Container>`)
	write("my-broken.xml", `<Container><Icon>https://example.com/x.png`)

	mock := &listMockDockerClient{listResp: client.ContainerListResult{Items: []containertypes.Summary{
		{ID: "1", Names: []string{"/labelled"}, Labels: map[string]string{"net.unraid.docker.icon": "https://example.com/label.png"}},
		{ID: "2", Names: []string{"/sonarr"}},
		{ID: "3", Names: []string{"/broken"}},
		{ID: "4", Names: []string{"/plain"}},
		{ID: "5", Names: []string{"/" + DrillContainerPrefix + string(DatabasePostgres) + "-1"}, Labels: map[string]string{DrillLabel: "true", drillLabelKind: string(DatabasePostgres), "net.unraid.docker.icon": "https://example.com/d.png"}},
		{ID: "6"},
	}}}
	got, err := (&ContainerHandler{cli: mock}).IconURLs(context.Background())
	if err != nil {
		t.Fatalf("IconURLs: %v", err)
	}
	want := map[string]string{
		"labelled": "https://example.com/label.png",
		"sonarr":   "https://example.com/sonarr-icon.png",
	}
	if len(got) != len(want) {
		t.Fatalf("IconURLs = %v, want %v", got, want)
	}
	for name, url := range want {
		if got[name] != url {
			t.Errorf("IconURLs[%q] = %q, want %q", name, got[name], url)
		}
	}

	mock.listErr = errors.New("docker down")
	if _, err := (&ContainerHandler{cli: mock}).IconURLs(context.Background()); err == nil {
		t.Error("IconURLs must report a listing error")
	}
}
