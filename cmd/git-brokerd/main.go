// Command git-brokerd holds GitHub tokens and signing keys, and gives service
// accounts limited access through it.
//
//	git-brokerd [flags]
//	git-brokerd login add -name NAME -can RIGHTS [-from MACHINE] [-data DIR]
//	git-brokerd login list | remove -name NAME [-data DIR]
//	git-brokerd -version
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/savid/git-broker/internal/broker"
	"github.com/savid/git-broker/internal/changes"
	"github.com/savid/git-broker/internal/gateway"
	"github.com/savid/git-broker/internal/github"
	"github.com/savid/git-broker/internal/httpd"
	"github.com/savid/git-broker/internal/machine"
	"github.com/savid/git-broker/internal/server"
	"github.com/savid/git-broker/internal/signing"
)

// version is set at build time: -ldflags "-X main.version=...".
var version = "dev"

const defaultData = "/var/lib/git-broker"

const (
	mb    = 1 << 20
	maxMB = 1 << 40
)

// githubName is what grants call GitHub.
const githubName = "github.com"

func main() {
	// Everything this writes is for its own user only.
	syscall.Umask(0o077)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	err := run(ctx, os.Args[1:], os.Stdout, os.Stderr)

	stop()

	if err != nil {
		fmt.Fprintln(os.Stderr, "git-brokerd:", err)
		os.Exit(1)
	}
}

type options struct {
	data            string
	listen          string
	url             string
	manageListen    string
	tlsCert, tlsKey string
	signEmail       string
	hold            time.Duration
	keepLog         time.Duration
	maxLog          int64
	maxCopies       int64
	tailscale       string
	fakeGitHub      string
	logFormat       string
	logLevel        slog.Level
	version         bool
}

// errHelp is returned when -h or -help was given; usage has been printed.
var errHelp = errors.New("help requested")

func parse(args []string, stderr io.Writer) (options, error) {
	o := options{logLevel: slog.LevelInfo}

	fs := flag.NewFlagSet("git-brokerd", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.StringVar(&o.data, "data", defaultData, "directory for the database, GitHub tokens and signing keys")
	fs.StringVar(&o.listen, "listen", ":443", "address for git and gh, always TLS")
	fs.StringVar(&o.url, "url", "", "where clients reach -listen, such as https://git-broker.example.ts.net (required)")
	fs.StringVar(&o.manageListen, "manage-listen", "127.0.0.1:8081", "address for the management API: loopback, or one IP address with TLS")
	fs.StringVar(&o.tlsCert, "tls-cert", "", "certificate for the -url host, as PEM; read again when it changes (required)")
	fs.StringVar(&o.tlsKey, "tls-key", "", "the certificate's private key, as PEM (required)")
	fs.StringVar(&o.signEmail, "sign-email", "", "sign only commits by this email; it has to be one of your GitHub account's")
	fs.DurationVar(&o.hold, "hold", 90*time.Second, "how long a request waits for an approval")
	fs.DurationVar(&o.keepLog, "keep-log", 90*24*time.Hour, "how long events and ended approvals are kept, at least 24h; 0 keeps them for ever")
	fs.Int64Var(&o.maxLog, "max-log", 1024, "how many MB the log can take before the oldest events of the account that takes the most are removed early; 0 for no limit")
	fs.Int64Var(&o.maxCopies, "max-copies", 10240, "how many MB the copies of repos can take before the least recently used ones are removed; 0 for no limit")
	fs.StringVar(&o.tailscale, "tailscale-socket", "", "tell machines apart by Tailscale device, asking the tailscaled at this socket, instead of by address")
	fs.StringVar(&o.fakeGitHub, "fake-github", "", "for tests: use the fake GitHub at this address instead of the real one")
	fs.StringVar(&o.logFormat, "log-format", "text", "log format: text or json")
	fs.TextVar(&o.logLevel, "log-level", o.logLevel, "log level: DEBUG, INFO, WARN or ERROR")
	fs.BoolVar(&o.version, "version", false, "print the version and exit")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return o, errHelp
		}

		return o, fmt.Errorf("flags: %w", err)
	}

	if o.version {
		return o, nil
	}

	return o, o.check(fs.Args())
}

func (o options) check(rest []string) error {
	if len(rest) > 0 {
		return fmt.Errorf("unknown argument %q", rest[0])
	}

	if o.logFormat != "text" && o.logFormat != "json" {
		return fmt.Errorf("-log-format %q: text or json", o.logFormat)
	}

	if u, err := url.Parse(o.url); err != nil || u.Scheme != "https" || u.Host == "" || u.Port() != "" || u.Path != "" {
		return fmt.Errorf("-url %q: want https:// and a host, without a port, because gh takes none", o.url)
	}

	if o.tlsCert == "" || o.tlsKey == "" {
		return errors.New("-tls-cert and -tls-key are required: tokens cross the network")
	}

	if o.hold <= 0 {
		return errors.New("-hold has to be longer than nothing")
	}

	if err := o.checkSizes(); err != nil {
		return err
	}

	_, err := loopback(o.manageListen)

	return err
}

// checkSizes refuses what would remove events while requests still run on them,
// and a size so large that it turns negative in bytes.
func (o options) checkSizes() error {
	if o.keepLog != 0 && o.keepLog < 24*time.Hour {
		return errors.New("-keep-log has to be 24h or longer, or 0 to keep events for ever")
	}

	if o.maxLog < 0 || o.maxLog > maxMB || o.maxLog > 0 && o.maxLog < 10 {
		return errors.New("-max-log has to be 10 MB or more, or 0 for no limit")
	}

	if o.maxCopies < 0 || o.maxCopies > maxMB {
		return errors.New("-max-copies has to be a number of MB, or 0 for no limit")
	}

	return nil
}

// loopback reports whether the management address stays on this host. An
// address that would listen everywhere is refused, because then agents reach
// it too.
func loopback(addr string) (bool, error) {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false, fmt.Errorf("-manage-listen: %w", err)
	}

	ip, err := netip.ParseAddr(host)
	if err != nil || ip.IsUnspecified() {
		return false, fmt.Errorf("-manage-listen %q: want one IP address, which no agent can reach", addr)
	}

	return ip.IsLoopback(), nil
}

func run(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	if len(args) > 0 && args[0] == "login" {
		return login(ctx, args[1:], stdout, stderr)
	}

	o, err := parse(args, stderr)
	if errors.Is(err, errHelp) {
		return nil
	}

	if err != nil {
		return err
	}

	if o.version {
		fmt.Fprintln(stdout, version)

		return nil
	}

	return serve(ctx, httpd.Logger(newLogger(stderr, o)).With("version", version), o)
}

func database(data string) string { return filepath.Join(data, "git-broker.db") }

func serve(ctx context.Context, log *slog.Logger, o options) error {
	if err := changes.CheckTools(ctx); err != nil {
		return err
	}

	cert, err := httpd.LoadCertificate(log, o.tlsCert, o.tlsKey)
	if err != nil {
		return err
	}

	b, err := broker.Open(ctx, log, database(o.data), broker.Options{KeepLog: o.keepLog, MaxLog: o.maxLog * mb})
	if err != nil {
		return err
	}
	defer func() { _ = b.Close() }()

	temp := filepath.Join(o.data, "tmp")
	for _, dir := range []string{temp, filepath.Join(o.data, "repos")} {
		if err = os.MkdirAll(dir, 0o700); err != nil {
			return fmt.Errorf("data directory: %w", err)
		}
	}

	gh, err := gitHub(o)
	if err != nil {
		return err
	}

	signer := signing.Signer{Dir: filepath.Join(o.data, "keys"), Emails: map[string]string{githubName: o.signEmail}}

	names := machine.ByAddress()
	if o.tailscale != "" {
		names = machine.ByTailscale(o.tailscale)
	}

	manage, err := server.New(log, server.Config{Broker: b, Signer: signer, Machine: names, Version: version})
	if err != nil {
		return err
	}

	local, err := loopback(o.manageListen)
	if err != nil {
		return err
	}

	manageCert := cert
	if local {
		manageCert = nil // it never leaves this host
	}

	copies := changes.NewReader(ctx, log, filepath.Join(o.data, "repos"), o.maxCopies*mb, gh.Transport.Proxy)
	defer copies.Close()

	manageHTTP := httpd.New(log, "management", manage, manageCert)
	manageHTTP.OnShutdown(manage.Stop)

	gatewayHTTP := httpd.New(log, "gateway", gateway.New(log, gateway.Config{
		Broker: b, GitHub: gh, Signer: signer, Machine: names, URL: o.url, Hold: o.hold, Temp: temp,
		Changes: copies,
	}), cert)

	go watchDisk(ctx, log, o.data, freeSpace)

	return both(ctx, b, listening{manageHTTP, o.manageListen}, listening{gatewayHTTP, o.listen})
}

type listening struct {
	*httpd.Server
	addr string
}

// both runs the two servers and the broker's clock until ctx ends or one of
// them fails.
func both(ctx context.Context, b *broker.Broker, servers ...listening) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	lns := make([]net.Listener, len(servers))

	for i, s := range servers {
		ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", s.addr)
		if err != nil {
			return fmt.Errorf("listen: %w", err)
		}
		defer func() { _ = ln.Close() }()

		lns[i] = ln
	}

	go b.Run(ctx)

	ended := make(chan error, len(servers))

	for i, s := range servers {
		go func() { ended <- s.Serve(ctx, lns[i]) }()
	}

	var errs error

	for range servers {
		errs = errors.Join(errs, <-ended)

		cancel()
	}

	return errs
}

func gitHub(o options) (*github.Client, error) {
	cfg := github.Config{Server: githubName, Tokens: filepath.Join(o.data, "tokens", githubName)}
	from := [3]string{"https://github.com", "https://api.github.com", "https://uploads.github.com"}

	if o.fakeGitHub != "" {
		from = [3]string{o.fakeGitHub, o.fakeGitHub, o.fakeGitHub + "/_uploads"}
	}

	for i, into := range []**url.URL{&cfg.Web, &cfg.API, &cfg.Uploads} {
		u, err := url.Parse(from[i])
		if err != nil || u.Host == "" {
			return nil, fmt.Errorf("-fake-github %q: want an address such as http://localhost:9300", o.fakeGitHub)
		}

		*into = u
	}

	return github.New(cfg), nil
}

// login manages the logins of the management API. It works on the database
// itself, so it needs this host and git-brokerd's own user, and no login can
// make another.
func login(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	usage := errors.New("want login add, login list or login remove")
	if len(args) == 0 {
		return usage
	}

	fs := flag.NewFlagSet("git-brokerd login "+args[0], flag.ContinueOnError)
	fs.SetOutput(stderr)

	data := fs.String("data", defaultData, "git-brokerd's -data directory")
	name := fs.String("name", "", "what the log calls this login")
	can := fs.String("can", "", "its rights: any of events, limits, approve, manage, with commas")
	from := fs.String("from", machine.Local, "the only machine it works from: local, an IP address, or a Tailscale device ID with -tailscale-socket")

	if err := fs.Parse(args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}

		return fmt.Errorf("flags: %w", err)
	}

	b, err := broker.Open(ctx, newLogger(stderr, options{}), database(*data), broker.Options{})
	if err != nil {
		return err
	}
	defer func() { _ = b.Close() }()

	switch args[0] {
	case "add":
		var rights []broker.Right
		for r := range strings.SplitSeq(*can, ",") {
			rights = append(rights, broker.Right(strings.TrimSpace(r)))
		}

		secret, addErr := b.AddLogin(ctx, broker.Login{Name: *name, Rights: rights, Machine: *from})
		if addErr == nil {
			fmt.Fprintln(stdout, secret)
		}

		return addErr
	case "remove":
		return b.RemoveLogin(ctx, *name)
	case "list":
		list, listErr := b.Logins(ctx)
		for _, l := range list {
			fmt.Fprintln(stdout, l.Name, "can", l.Rights, "from", l.Machine)
		}

		return listErr
	}

	return usage
}

// newLogger builds the process logger: text for a terminal, JSON for a log
// collector.
func newLogger(w io.Writer, o options) *slog.Logger {
	opts := &slog.HandlerOptions{Level: o.logLevel}
	if o.logFormat == "json" {
		return slog.New(slog.NewJSONHandler(w, opts))
	}

	return slog.New(slog.NewTextHandler(w, opts))
}
