package managementasset

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/buildinfo"
)

func testPanelHTML(tag, minimum string) string {
	return fmt.Sprintf(
		`<html><head><meta name="cpam-version" content=%q>`+
			`<meta name="cpam-minimum-server-version" content=%q></head></html>`, tag, minimum,
	)
}

func testOfficialPanelRelease(tag, minimum, body string) Release {
	return Release{
		TagName: tag,
		Body:    "- Required server: CLIProxyAPI v" + minimum,
		Assets: []releaseAsset{
			{
				Name: managementAssetName, Digest: fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(body))),
				BrowserDownloadURL: "https://github.com/example/panel/releases/download/" + tag + "/management.html",
			},
		},
	}
}

func setPanelTestServerVersion(t *testing.T, version string) {
	t.Helper()
	previous := buildinfo.Version
	buildinfo.Version = version
	t.Cleanup(func() { buildinfo.Version = previous })
}

func TestOfficialPanelUsesCompatibleVersionsForInstallAndReadback(t *testing.T) {
	const minimum, lowerTag, selectedTag = "8.1.38-aug.1", "v1.29.9-aug.1", "v1.29.9-aug.10"
	setPanelTestServerVersion(t, minimum)
	lower, selected := testPanelHTML(lowerTag, minimum), testPanelHTML(selectedTag, minimum)
	catalog := []Release{
		testOfficialPanelRelease("v1.30.0", "8.2.0", "incompatible"),
		testOfficialPanelRelease("v1.30.1", minimum, "prerelease"),
		testOfficialPanelRelease("v1.29.9-aug.15", minimum, "undeclared"),
		testOfficialPanelRelease("v1.29.9-aug.14", minimum, "missing digest"),
		testOfficialPanelRelease(lowerTag, minimum, lower),
		testOfficialPanelRelease(selectedTag, minimum, selected),
		testOfficialPanelRelease("v1.29.8-aug.3", "8.0.23-aug.7", "legacy"),
	}
	catalog[1].Prerelease = true
	catalog[2].Body = ""
	catalog[3].Assets[0].Digest = ""
	const custom = "https://mirror.example.invalid/repos/example/panel/releases"
	downloads := 0
	setManagementTestTransport(
		t, roundTripFunc(
			func(request *http.Request) (*http.Response, error) {
				if request.URL.Host == "api.github.com" {
					if strings.HasSuffix(request.URL.Path, "/releases") {
						data, err := json.Marshal(catalog)
						if err != nil {
							t.Fatal(err)
						}
						return managementTestResponse(request, 200, string(data)), nil
					}
					for _, release := range catalog {
						if strings.HasSuffix(request.URL.Path, "/tags/"+release.TagName) {
							data, err := json.Marshal(release)
							if err != nil {
								t.Fatal(err)
							}
							return managementTestResponse(request, 200, string(data)), nil
						}
					}
				}
				if request.URL.String() == custom+"/latest" {
					return managementTestResponse(
						request, 200, managementTestRelease("custom panel", custom+"/asset", "v1"),
					), nil
				}
				if request.URL.String() == custom+"/asset" {
					return managementTestResponse(request, 200, "custom panel"), nil
				}
				switch request.URL.String() {
				case catalog[4].Assets[0].BrowserDownloadURL:
					downloads++
					return managementTestResponse(request, 200, lower), nil
				case catalog[5].Assets[0].BrowserDownloadURL:
					downloads++
					return managementTestResponse(request, 200, selected), nil
				default:
					err := fmt.Errorf("unexpected request: %s", request.URL)
					t.Error(err)
					return nil, err
				}
			},
		),
	)
	dir := t.TempDir()
	path := filepath.Join(dir, managementAssetName)
	source, err := ResolveReleasesURL("")
	if err != nil {
		t.Fatal(err)
	}
	if updated, err := installManagementHTML(t.Context(), path, "", "", source, true); !updated || err != nil {
		t.Fatalf("first install = %t, %v", updated, err)
	}
	state, err := ReadManagementHTMLState(t.Context(), dir, "", "", "")
	if err != nil || !state.MatchesTarget {
		t.Fatalf("automatic readback = %+v, %v", state, err)
	}
	if updated, err := UpdateManagementHTMLWithResult(
		t.Context(), dir, "", "", "v1.29.8-aug.3",
	); updated || !errors.Is(err, ErrIncompatiblePanel) {
		t.Fatalf("explicit panel below the floor = %t, %v", updated, err)
	}
	if body, err := os.ReadFile(path); err != nil || string(body) != selected || downloads != 1 {
		t.Fatalf("incompatible release changed the installation: downloads=%d, error=%v", downloads, err)
	}
	if updated, err := UpdateManagementHTMLWithResult(t.Context(), dir, "", "", lowerTag); !updated || err != nil {
		t.Fatalf("explicit downgrade = %t, %v", updated, err)
	}
	if updated, err := UpdateManagementHTMLWithResult(
		t.Context(), dir, "", "", "v1.30.0",
	); updated || !errors.Is(err, ErrIncompatiblePanel) {
		t.Fatalf("incompatible explicit release = %t, %v", updated, err)
	}
	if updated, err := UpdateManagementHTMLWithResult(t.Context(), dir, "", "", ""); !updated || err != nil {
		t.Fatalf("automatic update from known digest = %t, %v", updated, err)
	}
	previousDownloads := downloads
	for _, current := range []string{testPanelHTML("v1.31.0", minimum), "unknown local panel"} {
		if err := os.WriteFile(path, []byte(current), 0o600); err != nil {
			t.Fatal(err)
		}
		updated, err := UpdateManagementHTMLWithResult(t.Context(), dir, "", "", "")
		if updated || (err != nil) != (current == "unknown local panel") {
			t.Fatalf("kept current panel = %t, %v", updated, err)
		}
		if body, err := os.ReadFile(path); err != nil || string(body) != current {
			t.Fatalf("current panel changed: %v", err)
		}
	}
	if downloads != previousDownloads {
		t.Fatalf("protected panels requested a download: %d -> %d", previousDownloads, downloads)
	}
	if updated, err := UpdateManagementHTMLWithResult(
		t.Context(), t.TempDir(), "", custom, "",
	); !updated || err != nil {
		t.Fatalf("custom latest = %t, %v", updated, err)
	}
}

func TestPanelBuildMetadataMustMatchRelease(t *testing.T) {
	setPanelTestServerVersion(t, "8.1.3-aug.1")
	const tag, minimum = "v1.29.2-aug.1", "8.0.23-aug.7"
	source, err := ResolveReleasesURL("")
	if err != nil {
		t.Fatal(err)
	}
	release := testOfficialPanelRelease(tag, minimum, testPanelHTML(tag, minimum))
	for _, tc := range []struct{ name, body string }{
		{"wrong tag", testPanelHTML("v1.29.2-aug.2", minimum)},
		{"different backend", testPanelHTML(tag, "8.0.23-aug.6")},
		{"missing metadata", "old panel"},
		{
			"duplicate metadata", strings.ReplaceAll(
				testPanelHTML(tag, minimum), "</head>",
				`<meta name="cpam-version" content="v1.29.2-aug.1"></head>`,
			),
		},
	} {
		t.Run(
			tc.name, func(t *testing.T) {
				if err := verifyPanelBuild(source, release, []byte(tc.body)); err == nil {
					t.Fatal("accepted a mismatched build")
				}
			},
		)
	}
	if err := verifyPanelBuild(source, release, []byte(testPanelHTML(tag, minimum))); err != nil {
		t.Fatal(err)
	}
	older := testOfficialPanelRelease("v1.25.0-aug.1", "8.0.23-aug.1", "legacy panel")
	older.Body += " or newer"
	if err := verifyPanelBuild(source, older, []byte("legacy panel")); err != nil {
		t.Fatalf("legacy release: %v", err)
	}
	legacy := []Release{
		{TagName: "v1.26.0-aug.7", Assets: release.Assets},
		{TagName: "v1.26.0-aug.6", Assets: release.Assets},
	}
	for i, want := range []string{"8.0.23-aug.7", "8.0.23-aug.1"} {
		if got, err := releaseMinimumServer(legacy[i], true); err != nil || got != want {
			t.Fatalf("legacy minimum for %s = %s, %v", legacy[i].TagName, got, err)
		}
	}
	if choice := SelectCompatiblePanelRelease(source, legacy, "8.1.38-aug.1"); choice != nil {
		t.Fatalf("recommended an unsupported legacy build: %s", choice.TagName)
	}
}

func TestOfficialPanelSelectionUsesVerifiedFloor(t *testing.T) {
	source, err := ResolveReleasesURL("")
	if err != nil {
		t.Fatal(err)
	}
	const server = "8.1.38-aug.1"
	older := testOfficialPanelRelease("v1.29.8-aug.3", "8.0.23-aug.7", "cleanup without a preview ID")
	if choice := SelectCompatiblePanelRelease(source, []Release{older}, server); choice != nil {
		t.Fatalf("recommended a panel below the server's minimum: %s", choice.TagName)
	}
	floor := testOfficialPanelRelease("v1.29.9-aug.1", server, "cleanup with a preview ID")
	choice := SelectCompatiblePanelRelease(source, []Release{older, floor}, server)
	if choice == nil || choice.TagName != floor.TagName {
		t.Fatalf("selection at the server's minimum = %+v, want %s", choice, floor.TagName)
	}
	if choice := SelectCompatiblePanelRelease(source, []Release{floor}, "8.1.31-aug.2"); choice != nil {
		t.Fatalf("recommended a panel whose backend requirement is unmet: %s", choice.TagName)
	}
}
