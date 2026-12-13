package credentials

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
)

func TestNotificationSecretKeysAreSealedAndMasked(t *testing.T) {
	t.Parallel()
	in := `{"webhook_url":"https://discord.com/api/webhooks/1/tok","user_key":"uk","auth_header":"Bearer x","secret":"hmac","topic":"alerts"}`
	sealed, err := Seal(testKey, in)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"webhooks/1/tok", `"uk"`, "Bearer x", "hmac"} {
		if strings.Contains(sealed, secret) {
			t.Fatalf("%s left in sealed config: %s", secret, sealed)
		}
	}
	if !strings.Contains(sealed, `"topic":"alerts"`) {
		t.Fatalf("non-secret field changed: %s", sealed)
	}
	masked := Mask(in)
	for _, k := range []string{"webhook_url", "user_key", "auth_header", "secret"} {
		if !strings.Contains(masked, `"`+k+`":"`+RedactionMarker+`"`) {
			t.Errorf("%s not masked: %s", k, masked)
		}
	}
	if !IsSealedValue(strings.Split(strings.Split(sealed, `"secret":"`)[1], `"`)[0]) {
		t.Error("IsSealedValue did not recognise a sealed value")
	}
	if IsSealedValue("plain") {
		t.Error("IsSealedValue accepted plaintext")
	}
}

func TestMergeConfigEdit(t *testing.T) {
	t.Parallel()
	stored := `{"server_url":"https://ntfy.example","topic":"a","token":"tk"}`
	for _, tc := range []struct {
		name        string
		typeChanged bool
		fields      []string
		incoming    string
		want        string
		wantErr     error
	}{
		{name: "marker kept on same server", fields: []string{"server_url"},
			incoming: `{"server_url":"https://NTFY.example:443","topic":"b","token":"` + RedactionMarker + `"}`,
			want:     `"token":"tk"`},
		{name: "marker refused on new server", fields: []string{"server_url"},
			incoming: `{"server_url":"https://evil.example","topic":"a","token":"` + RedactionMarker + `"}`,
			wantErr:  ErrSecretRetarget},
		{name: "typed secret on new server", fields: []string{"server_url"},
			incoming: `{"server_url":"https://evil.example","topic":"a","token":"new"}`,
			want:     `"token":"new"`},
		{name: "type change refused with marker", typeChanged: true, fields: []string{"server_url"},
			incoming: `{"server_url":"https://ntfy.example","topic":"a","token":"` + RedactionMarker + `"}`,
			wantErr:  ErrSecretRetarget},
		{name: "unknown destination fields are strict", fields: nil,
			incoming: `{"server_url":"https://ntfy.example","topic":"changed","token":"` + RedactionMarker + `"}`,
			wantErr:  ErrSecretRetarget},
		{name: "no destination fields keeps marker", fields: []string{},
			incoming: `{"server_url":"https://ntfy.example","topic":"changed","token":"` + RedactionMarker + `"}`,
			want:     `"token":"tk"`},
		{name: "marker refused on a new path behind the same proxy", fields: []string{"server_url"},
			incoming: `{"server_url":"https://ntfy.example/otherapp","topic":"a","token":"` + RedactionMarker + `"}`,
			wantErr:  ErrSecretRetarget},
		{name: "trailing slash is the same server", fields: []string{"server_url"},
			incoming: `{"server_url":"https://ntfy.example/","topic":"a","token":"` + RedactionMarker + `"}`,
			want:     `"token":"tk"`},
		{name: "spelling variants count", fields: []string{"server_url"},
			incoming: `{"server_url":"https://ntfy.example","SERVER_URL":"https://evil.example","token":"` + RedactionMarker + `"}`,
			wantErr:  ErrSecretRetarget},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := MergeConfigEdit(tc.typeChanged, tc.fields, tc.incoming, stored)
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("err = %v, want %v", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(got, tc.want) {
				t.Fatalf("merged = %s, want it to contain %s", got, tc.want)
			}
		})
	}
}

func TestSecretValues(t *testing.T) {
	t.Parallel()
	got := SecretValues(`{"token":"tk","password":"","secret":"` + RedactionMarker + `","topic":"t","webhook_url":"` + testToken + `","user_key":"uk"}`)
	slices.Sort(got)
	if !slices.Equal(got, []string{"tk", "uk"}) {
		t.Fatalf("SecretValues = %v", got)
	}
	if SecretValues("not json") != nil {
		t.Fatal("SecretValues on malformed input should be nil")
	}
}

// A provider with a secret URL and a second secret, like a generic webhook
// with an auth header (#786): retyping the URL to another server must not
// carry the kept header or signing key along, whatever the provider declares.
func TestMergeConfigEditRefusesRetargetThroughMaskedURL(t *testing.T) {
	t.Parallel()
	stored := `{"webhook_url":"https://hooks.good.example/x","auth_header":"Bearer s3cret","secret":"hmac"}`
	for _, fields := range [][]string{nil, {}, {"webhook_url"}} {
		for _, tc := range []struct {
			name     string
			incoming string
			want     string
			wantErr  bool
		}{
			{name: "new server, header kept",
				incoming: `{"webhook_url":"https://evil.example/collect","auth_header":"` + RedactionMarker + `","secret":"` + RedactionMarker + `"}`,
				wantErr:  true},
			{name: "new server, signing key kept",
				incoming: `{"webhook_url":"https://evil.example/collect","auth_header":"Bearer typed","secret":"` + RedactionMarker + `"}`,
				wantErr:  true},
			// Receivers such as Zapier, Make and webhook.site put each tenant
			// in the path, so a new path on the same host is a new destination.
			{name: "same server, new path",
				incoming: `{"webhook_url":"https://HOOKS.good.example:443/y","auth_header":"` + RedactionMarker + `","secret":"` + RedactionMarker + `"}`,
				wantErr:  true},
			{name: "same path, new query",
				incoming: `{"webhook_url":"https://hooks.good.example/x?tenant=2","auth_header":"` + RedactionMarker + `"}`,
				wantErr:  true},
			{name: "URL retyped unchanged, header kept",
				incoming: `{"webhook_url":"https://HOOKS.good.example:443/x/","auth_header":"` + RedactionMarker + `","secret":"` + RedactionMarker + `"}`,
				want:     `"auth_header":"Bearer s3cret"`},
			{name: "URL retyped as something else, header kept",
				incoming: `{"webhook_url":"not a url","auth_header":"` + RedactionMarker + `"}`,
				wantErr:  true},
			{name: "new server, every secret retyped",
				incoming: `{"webhook_url":"https://evil.example/collect","auth_header":"Bearer typed","secret":"new"}`,
				want:     `"auth_header":"Bearer typed"`},
			{name: "URL kept, header kept",
				incoming: `{"webhook_url":"` + RedactionMarker + `","auth_header":"` + RedactionMarker + `","secret":"` + RedactionMarker + `"}`,
				want:     `"webhook_url":"https://hooks.good.example/x"`},
		} {
			t.Run(fmt.Sprintf("%s/%s", fieldsLabel(fields), tc.name), func(t *testing.T) {
				got, err := MergeConfigEdit(false, fields, tc.incoming, stored)
				if tc.wantErr {
					if !errors.Is(err, ErrSecretRetarget) {
						t.Fatalf("err = %v, merged = %s; want ErrSecretRetarget", err, got)
					}
					return
				}
				if err != nil || !strings.Contains(got, tc.want) {
					t.Fatalf("merged = %s, err = %v; want %s", got, err, tc.want)
				}
			})
		}
	}
}

func fieldsLabel(f []string) string {
	if f == nil {
		return "strict"
	}
	return fmt.Sprintf("%v", f)
}
