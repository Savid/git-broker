package machine_test

import (
	"net"
	"net/http"
	"path/filepath"
	"testing"

	"github.com/savid/git-broker/internal/machine"
)

func TestByAddress(t *testing.T) {
	t.Parallel()

	for addr, want := range map[string]string{
		"10.0.0.2:1234":          "10.0.0.2",
		"[::ffff:10.0.0.2]:1234": "10.0.0.2",
		"127.0.0.1:1":            machine.Local,
		"[::1]:1":                machine.Local,
		"nonsense":               "",
	} {
		if got, err := machine.ByAddress().Name(t.Context(), addr); got != want || (err == nil) != (want != "") {
			t.Errorf("Name(%s) = %q, %v, want %q", addr, got, err, want)
		}
	}
}

func TestByTailscale(t *testing.T) {
	t.Parallel()

	socket := filepath.Join(t.TempDir(), "s")

	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "unix", socket)
	if err != nil {
		t.Fatal(err)
	}

	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { //nolint:gosec // closed with the test
		switch {
		case r.URL.Path != "/localapi/v0/whois" || r.Host != "local-tailscaled.sock":
			http.Error(w, "", http.StatusForbidden)
		case r.URL.Query().Get("addr") == "100.64.0.1:1234":
			_, _ = w.Write([]byte(`{"Node":{"ID":1,"StableID":"nAbC","Name":"orb."},"UserProfile":{}}`))
		case r.URL.Query().Get("addr") == "100.64.0.2:1234":
			_, _ = w.Write([]byte(`{"Node":{}}`))
		default:
			http.Error(w, "no match for IP:port", http.StatusNotFound)
		}
	})}

	go func() { _ = srv.Serve(ln) }()

	t.Cleanup(func() { _ = srv.Close() })

	names := machine.ByTailscale(socket)

	for addr, want := range map[string]string{
		"100.64.0.1:1234": "nAbC",
		"100.64.0.2:1234": "", // a device with no name
		"192.168.0.9:1":   "", // not on the tailnet
		"127.0.0.1:1":     machine.Local,
	} {
		if got, nameErr := names.Name(t.Context(), addr); got != want || (nameErr == nil) != (want != "") {
			t.Errorf("Name(%s) = %q, %v, want %q", addr, got, nameErr, want)
		}
	}

	if _, err = machine.ByTailscale(socket+"x").Name(t.Context(), "100.64.0.1:1234"); err == nil {
		t.Error("named a machine without tailscaled")
	}
}
