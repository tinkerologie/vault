package engine

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/image"
	"github.com/moby/moby/client"
)

const (
	testDigestA = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	testDigestB = "sha256:fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210"
)

func TestParseContainerImageRef(t *testing.T) {
	t.Parallel()

	t.Run("valid docker hub ref normalizes digest", func(t *testing.T) {
		raw := `{"version":1,"disposition":"digest","image":"nginx:1.27","digest":"nginx@` + testDigestA + `"}`
		got, err := ParseContainerImageRef([]byte(raw))
		if err != nil {
			t.Fatalf("ParseContainerImageRef error = %v", err)
		}
		if got.Version != 1 || got.Disposition != ImageDispositionDigest || got.Image != "nginx:1.27" {
			t.Fatalf("unexpected ref: %+v", got)
		}
		wantDigest := "docker.io/library/nginx@" + testDigestA
		if got.Digest != wantDigest {
			t.Fatalf("Digest = %q, want %q", got.Digest, wantDigest)
		}
	})

	t.Run("valid ghcr ref", func(t *testing.T) {
		raw := `{"version":1,"disposition":"digest","image":"ghcr.io/linuxserver/plex:latest","digest":"ghcr.io/linuxserver/plex@` + testDigestA + `"}`
		got, err := ParseContainerImageRef([]byte(raw))
		if err != nil {
			t.Fatalf("ParseContainerImageRef error = %v", err)
		}
		if got.Digest != "ghcr.io/linuxserver/plex@"+testDigestA {
			t.Fatalf("Digest = %q", got.Digest)
		}
	})

	cases := []struct {
		name string
		raw  string
	}{
		{"empty", ``},
		{"malformed json", `{not json`},
		{"oversized", `{"version":1,"disposition":"digest","image":"` + strings.Repeat("a", MaxContainerImageRefBytes) + `","digest":"nginx@` + testDigestA + `"}`},
		{"wrong version 0", `{"version":0,"disposition":"digest","image":"nginx:1.27","digest":"nginx@` + testDigestA + `"}`},
		{"wrong version 2", `{"version":2,"disposition":"digest","image":"nginx:1.27","digest":"nginx@` + testDigestA + `"}`},
		{"wrong disposition", `{"version":1,"disposition":"archive","image":"nginx:1.27","digest":"nginx@` + testDigestA + `"}`},
		{"missing image", `{"version":1,"disposition":"digest","image":"","digest":"nginx@` + testDigestA + `"}`},
		{"missing digest", `{"version":1,"disposition":"digest","image":"nginx:1.27","digest":""}`},
		{"tag instead of digest", `{"version":1,"disposition":"digest","image":"nginx:1.27","digest":"nginx:1.27"}`},
		{"non-sha256 algorithm", `{"version":1,"disposition":"digest","image":"nginx:1.27","digest":"nginx@sha512:` + strings.Repeat("a", 128) + `"}`},
		{"short sha256 hex", `{"version":1,"disposition":"digest","image":"nginx:1.27","digest":"nginx@sha256:abcd"}`},
		{"uppercase sha256 hex", `{"version":1,"disposition":"digest","image":"nginx:1.27","digest":"nginx@sha256:` + strings.Repeat("A", 64) + `"}`},
		{"whitespace around digest", `{"version":1,"disposition":"digest","image":"nginx:1.27","digest":" nginx@` + testDigestA + ` "}`},
		{"invalid image syntax", `{"version":1,"disposition":"digest","image":"INVALID::IMAGE!!","digest":"nginx@` + testDigestA + `"}`},
		{"invalid digest syntax", `{"version":1,"disposition":"digest","image":"nginx:1.27","digest":"INVALID::DIGEST!!"}`},
		{"cross-repository mismatch", `{"version":1,"disposition":"digest","image":"nginx:1.27","digest":"evil.example/nginx@` + testDigestA + `"}`},
		{"canonical image differs from digest", `{"version":1,"disposition":"digest","image":"nginx@` + testDigestA + `","digest":"nginx@` + testDigestB + `"}`},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := ParseContainerImageRef([]byte(tc.raw)); err == nil {
				t.Fatalf("ParseContainerImageRef(%s) succeeded, want error", tc.name)
			}
		})
	}
}

func TestResolveRunningImageDigest_InspectsRunningImageIDNotTag(t *testing.T) {
	t.Parallel()

	var inspectedRefs []string
	cli := &fakeDocker458{
		containerInspect: func(_ context.Context, _ string) (client.ContainerInspectResult, error) {
			return client.ContainerInspectResult{
				Container: container.InspectResponse{
					ID:    "cid-1",
					Image: "sha256:running-image-id",
					Config: &container.Config{
						Image: "ghcr.io/org/app:latest",
					},
				},
			}, nil
		},
		imageInspect: func(_ context.Context, imageID string) (client.ImageInspectResult, error) {
			inspectedRefs = append(inspectedRefs, imageID)
			if imageID == "sha256:running-image-id" {
				return client.ImageInspectResult{
					InspectResponse: image.InspectResponse{
						ID:          "sha256:running-image-id",
						RepoDigests: []string{"ghcr.io/org/app@" + testDigestA},
					},
				}, nil
			}
			return client.ImageInspectResult{
				InspectResponse: image.InspectResponse{
					ID:          "sha256:newer-tag-id",
					RepoDigests: []string{"ghcr.io/org/app@" + testDigestB},
				},
			}, nil
		},
	}

	h := &ContainerHandler{cli: cli}
	imgTag, digestRef, fallback, ok := h.ResolveRunningImageDigest(context.Background(), "cid-1", "app")
	if !ok {
		t.Fatalf("expected inspectOK=true")
	}
	if fallback != "" {
		t.Fatalf("unexpected fallback reason: %q", fallback)
	}
	if imgTag != "ghcr.io/org/app:latest" {
		t.Fatalf("imageTag = %q, want ghcr.io/org/app:latest", imgTag)
	}
	if digestRef != "ghcr.io/org/app@"+testDigestA {
		t.Fatalf("digestRef = %q, want running image digest %s", digestRef, testDigestA)
	}
	if len(inspectedRefs) != 1 || inspectedRefs[0] != "sha256:running-image-id" {
		t.Fatalf("inspectedRefs = %v, want [sha256:running-image-id]", inspectedRefs)
	}
}

func TestResolveRunningImageDigest_FallbackCases(t *testing.T) {
	t.Parallel()

	t.Run("local digest-less image returns fallback reason", func(t *testing.T) {
		cli := &fakeDocker458{
			containerInspect: func(_ context.Context, _ string) (client.ContainerInspectResult, error) {
				return client.ContainerInspectResult{
					Container: container.InspectResponse{
						ID:     "cid-local",
						Image:  "sha256:local-only",
						Config: &container.Config{Image: "my-local-app:dev"},
					},
				}, nil
			},
			imageInspect: func(_ context.Context, _ string) (client.ImageInspectResult, error) {
				return client.ImageInspectResult{
					InspectResponse: image.InspectResponse{
						ID:          "sha256:local-only",
						RepoDigests: nil,
					},
				}, nil
			},
		}
		h := &ContainerHandler{cli: cli}
		_, digestRef, fallback, ok := h.ResolveRunningImageDigest(context.Background(), "cid-local", "localapp")
		if !ok {
			t.Fatal("expected inspectOK=true")
		}
		if digestRef != "" || fallback == "" {
			t.Fatalf("digestRef=%q fallback=%q, want empty digest and non-empty fallback reason", digestRef, fallback)
		}
	})

	t.Run("cross-repository digest only returns fallback reason", func(t *testing.T) {
		cli := &fakeDocker458{
			containerInspect: func(_ context.Context, _ string) (client.ContainerInspectResult, error) {
				return client.ContainerInspectResult{
					Container: container.InspectResponse{
						ID:     "cid-retag",
						Image:  "sha256:retagged",
						Config: &container.Config{Image: "my-local-app:dev"},
					},
				}, nil
			},
			imageInspect: func(_ context.Context, _ string) (client.ImageInspectResult, error) {
				return client.ImageInspectResult{
					InspectResponse: image.InspectResponse{
						ID:          "sha256:retagged",
						RepoDigests: []string{"ghcr.io/other/repo@" + testDigestA},
					},
				}, nil
			},
		}
		h := &ContainerHandler{cli: cli}
		_, digestRef, fallback, ok := h.ResolveRunningImageDigest(context.Background(), "cid-retag", "retagged")
		if !ok {
			t.Fatal("expected inspectOK=true")
		}
		if digestRef != "" || fallback == "" {
			t.Fatalf("digestRef=%q fallback=%q, want empty digest and non-empty fallback reason", digestRef, fallback)
		}
	})

	t.Run("image inspect error returns fallback reason", func(t *testing.T) {
		cli := &fakeDocker458{
			containerInspect: func(_ context.Context, _ string) (client.ContainerInspectResult, error) {
				return client.ContainerInspectResult{
					Container: container.InspectResponse{
						ID:     "cid-err",
						Image:  "sha256:missing",
						Config: &container.Config{Image: "nginx:1.27"},
					},
				}, nil
			},
			imageInspect: func(_ context.Context, _ string) (client.ImageInspectResult, error) {
				return client.ImageInspectResult{}, errors.New("image missing")
			},
		}
		h := &ContainerHandler{cli: cli}
		_, digestRef, fallback, ok := h.ResolveRunningImageDigest(context.Background(), "cid-err", "nginx")
		if !ok {
			t.Fatal("expected inspectOK=true")
		}
		if digestRef != "" || fallback == "" {
			t.Fatalf("digestRef=%q fallback=%q, want empty digest and non-empty fallback reason", digestRef, fallback)
		}
	})

	t.Run("nil client and container lookup fallback by name", func(t *testing.T) {
		var nilHandler *ContainerHandler
		if _, _, _, ok := nilHandler.ResolveRunningImageDigest(context.Background(), "cid", "app"); ok {
			t.Fatal("nil handler must report inspectOK=false")
		}

		// Lookup by containerID fails, falls back to containerName, image already canonical sha256.
		cli := &fakeDocker458{
			containerInspect: func(_ context.Context, ref string) (client.ContainerInspectResult, error) {
				if ref == "stale-id" {
					return client.ContainerInspectResult{}, errors.New("not found")
				}
				return client.ContainerInspectResult{
					Container: container.InspectResponse{
						ID:     "new-id",
						Image:  "",
						Config: &container.Config{Image: "nginx@" + testDigestA},
					},
				}, nil
			},
		}
		h := &ContainerHandler{cli: cli}
		_, digestRef, fallback, ok := h.ResolveRunningImageDigest(context.Background(), "stale-id", "web")
		if !ok || fallback != "" || digestRef != "docker.io/library/nginx@"+testDigestA {
			t.Fatalf("got ok=%v digest=%q fallback=%q", ok, digestRef, fallback)
		}

		// Empty configured image returns fallback reason.
		cliEmpty := &fakeDocker458{
			containerInspect: func(_ context.Context, _ string) (client.ContainerInspectResult, error) {
				return client.ContainerInspectResult{
					Container: container.InspectResponse{ID: "c-empty", Config: &container.Config{Image: ""}},
				}, nil
			},
		}
		_, digestRef, fallback, ok = (&ContainerHandler{cli: cliEmpty}).ResolveRunningImageDigest(context.Background(), "c-empty", "empty")
		if !ok || digestRef != "" || fallback == "" {
			t.Fatalf("empty image: ok=%v digest=%q fallback=%q", ok, digestRef, fallback)
		}

		// Both ID and name inspect fail -> inspectOK=false.
		cliFail := &fakeDocker458{
			containerInspect: func(_ context.Context, _ string) (client.ContainerInspectResult, error) {
				return client.ContainerInspectResult{}, errors.New("gone")
			},
		}
		if _, _, _, ok := (&ContainerHandler{cli: cliFail}).ResolveRunningImageDigest(context.Background(), "cid", "gone"); ok {
			t.Fatal("expected inspectOK=false when container inspect fails")
		}
	})
}

func TestTaggedCanonicalDigestNormalization(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name          string
		taggedRef     string
		wantCanonical string
		dockerRepoDig string
	}{
		{
			name:          "docker hub tagged canonical",
			taggedRef:     "nginx:1.27@" + testDigestA,
			wantCanonical: "docker.io/library/nginx@" + testDigestA,
			dockerRepoDig: "nginx@" + testDigestA,
		},
		{
			name:          "custom registry tagged canonical",
			taggedRef:     "ghcr.io/org/app:v2@" + testDigestA,
			wantCanonical: "ghcr.io/org/app@" + testDigestA,
			dockerRepoDig: "ghcr.io/org/app@" + testDigestA,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotParsed, err := ParseCanonicalSHA256Digest(tc.taggedRef)
			if err != nil {
				t.Fatalf("ParseCanonicalSHA256Digest(%q) err = %v", tc.taggedRef, err)
			}
			if gotParsed != tc.wantCanonical {
				t.Fatalf("ParseCanonicalSHA256Digest(%q) = %q, want %q", tc.taggedRef, gotParsed, tc.wantCanonical)
			}

			gotBackupRef, err := backupImageRef(tc.taggedRef, nil)
			if err != nil {
				t.Fatalf("backupImageRef(%q, nil) err = %v", tc.taggedRef, err)
			}
			if gotBackupRef != tc.wantCanonical {
				t.Fatalf("backupImageRef(%q, nil) = %q, want %q", tc.taggedRef, gotBackupRef, tc.wantCanonical)
			}

			gotFromRepoDigests, err := backupImageRef(strings.Split(tc.taggedRef, "@")[0], []string{tc.taggedRef})
			if err != nil {
				t.Fatalf("backupImageRef(tag, [%q]) err = %v", tc.taggedRef, err)
			}
			if gotFromRepoDigests != tc.wantCanonical {
				t.Fatalf("backupImageRef(tag, [%q]) = %q, want %q", tc.taggedRef, gotFromRepoDigests, tc.wantCanonical)
			}

			raw := `{"version":1,"disposition":"digest","image":"` + tc.taggedRef + `","digest":"` + tc.taggedRef + `"}`
			ref, err := ParseContainerImageRef([]byte(raw))
			if err != nil {
				t.Fatalf("ParseContainerImageRef(%s) err = %v", raw, err)
			}
			if ref.Digest != tc.wantCanonical {
				t.Fatalf("ParseContainerImageRef Digest = %q, want %q", ref.Digest, tc.wantCanonical)
			}

			// Simulate Docker daemon returning tagless RepoDigests after pull.
			pulled := false
			cli := &fakeDocker458{
				imageInspect: func(_ context.Context, ref string) (client.ImageInspectResult, error) {
					if !pulled {
						return client.ImageInspectResult{}, errors.New("not found")
					}
					if ref != tc.wantCanonical {
						return client.ImageInspectResult{}, errors.New("unexpected inspect ref: " + ref)
					}
					return client.ImageInspectResult{
						InspectResponse: image.InspectResponse{
							ID:          "sha256:pulled-id",
							RepoDigests: []string{tc.dockerRepoDig},
						},
					}, nil
				},
				imagePull: func(_ context.Context, ref string) (client.ImagePullResponse, error) {
					if ref != tc.wantCanonical {
						return nil, errors.New("unexpected pull ref: " + ref)
					}
					pulled = true
					return &fakePullResponse{Reader: strings.NewReader("")}, nil
				},
			}
			if err := pinBackupImage(context.Background(), cli, tc.taggedRef, gotBackupRef); err != nil {
				t.Fatalf("pinBackupImage(%q, %q) err = %v", tc.taggedRef, gotBackupRef, err)
			}
			if !pulled {
				t.Fatalf("expected ImagePull to be invoked for %s", tc.wantCanonical)
			}
		})
	}
}
