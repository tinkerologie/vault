package credentials

import (
	"errors"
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
			incoming: `{"server_url":"https://x.example","topic":"changed","token":"` + RedactionMarker + `"}`,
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
