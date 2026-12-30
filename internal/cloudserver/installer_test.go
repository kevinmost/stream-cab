package cloudserver

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestDaemonInstallerRedirect(t *testing.T) {
	const releases = "https://github.com/kevinmost/stream-cab/releases/"
	for version, want := range map[string]string{
		"v1.2.3": releases + "download/v1.2.3/install-daemon.exe",
		"dev":    releases + "latest/download/install-daemon.exe",
		// A deploy by hand between two releases.
		"v1.2.3-2-g51a12db": releases + "latest/download/install-daemon.exe",
	} {
		s := &Server{cfg: Config{ServerVersion: version, ReleaseRepo: defaultReleaseRepo}}
		w := httptest.NewRecorder()
		s.handleDaemonInstaller(w, httptest.NewRequest(http.MethodGet, "/install-daemon.exe", nil))
		if w.Code != http.StatusFound || w.Header().Get("Location") != want {
			t.Errorf("%s: %d %q", version, w.Code, w.Header().Get("Location"))
		}
	}
}
