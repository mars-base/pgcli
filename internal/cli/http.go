package cli

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"
	"golang.org/x/crypto/bcrypt"
	"golang.org/x/term"

	"github.com/mars-base/pgcli/internal/certgen"
	"github.com/mars-base/pgcli/internal/config"
	"github.com/mars-base/pgcli/internal/httpd"
	"github.com/mars-base/pgcli/internal/platform"
	"github.com/mars-base/pgcli/internal/tlsca"
)

const (
	httpDefaultPort   = 18080
	httpDefaultListen = "127.0.0.1"
	httpPortTries     = 100
	httpReadyTimeout  = 3 * time.Second
	httpStopGrace     = 5 * time.Second
)

func init() {
	rootCmd.AddCommand(httpCmd)
	httpCmd.AddCommand(httpStartCmd)
	httpCmd.AddCommand(httpStopCmd)
	httpCmd.AddCommand(httpRestartCmd)
	httpCmd.AddCommand(httpStatusCmd)
	httpCmd.AddCommand(httpHtpasswdCmd)
	httpCmd.AddCommand(httpServeCmd)

	httpStartCmd.Flags().String("name", "", "server name used by status/stop (default \"http-<requested-port>\"; a running server with the same name gets a -2/-3 suffix)")
	httpStartCmd.Flags().Int("port", httpDefaultPort, "listen port; if it is taken, the next free port is tried automatically (up to 100)")
	httpStartCmd.Flags().String("listen", httpDefaultListen, "listen address (default 127.0.0.1; use 0.0.0.0 to share on the network)")
	httpStartCmd.Flags().String("dir", ".", "directory to serve (made absolute at start)")
	httpStartCmd.Flags().Bool("tls", false, "serve HTTPS with a generated self-signed certificate under <base_dir>/http/tls/<name>/")
	httpStartCmd.Flags().String("tls-cert", "", "use this certificate file instead of generating one (implies --tls)")
	httpStartCmd.Flags().String("tls-key", "", "private key for --tls-cert")
	httpStartCmd.Flags().Bool("allow-delete", false, "expose a delete button per row in the listing and accept HTTP DELETE, removing a directory with everything in it (combine with --auth to require a login)")
	httpStartCmd.Flags().Bool("allow-upload", false, "expose an upload form in each listing and accept multipart POST into the listed directory (combine with --auth to require a login)")
	httpStartCmd.Flags().Bool("allow-dir", false, "expose a \"new folder\" form in each listing and accept creating directories from a relative path (combine with --auth to require a login)")
	httpStartCmd.Flags().String("max-upload", "1G", "maximum size of one upload request, all files combined (e.g. 512M, 2G, or a byte count)")
	httpStartCmd.Flags().String("admin-ip", "", "restrict the write modes (delete/upload/mkdir) to these source IPs, comma separated; other sources get a read-only listing and 403 on writes (default: no restriction)")
	httpStartCmd.Flags().StringArray("auth", nil, "require HTTP Basic Auth: USER:PASSWORD, repeatable for multiple users (the password may contain ':')")
	httpStartCmd.Flags().StringArray("auth-env", nil, "read Basic Auth USER:PASSWORD from this environment variable, repeatable")
	httpStartCmd.Flags().StringArray("auth-file", nil, "read Basic Auth users from an htpasswd file with bcrypt entries (as written by 'htpasswd -B' or 'pg http htpasswd'), repeatable")

	httpHtpasswdCmd.Flags().String("file", "", "htpasswd file to create or update (default <base_dir>/http/htpasswd)")

	httpStopCmd.Flags().Bool("all", false, "stop every pg http server")
	httpStopCmd.Flags().Duration("timeout", httpStopGrace, "how long to wait for a graceful shutdown before SIGKILL")

	httpRestartCmd.Flags().Bool("all", false, "restart every pg http server")
	httpRestartCmd.Flags().Duration("timeout", httpStopGrace, "how long to wait for a graceful shutdown before SIGKILL")

	httpServeCmd.Flags().String("name", "", "server name (for status/stop bookkeeping)")
	httpServeCmd.Flags().Int("port", httpDefaultPort, "listen port")
	httpServeCmd.Flags().String("listen", httpDefaultListen, "listen address")
	httpServeCmd.Flags().String("dir", ".", "directory to serve")
	httpServeCmd.Flags().String("tls-cert", "", "certificate file")
	httpServeCmd.Flags().String("tls-key", "", "private key file")
	httpServeCmd.Flags().Bool("allow-delete", false, "allow HTTP DELETE of files and directories")
	httpServeCmd.Flags().Bool("allow-upload", false, "allow multipart POST uploads")
	httpServeCmd.Flags().Bool("allow-dir", false, "allow directory creation via POSTed relative path")
	httpServeCmd.Flags().String("max-upload", "1G", "maximum size of one upload request, all files combined")
	httpServeCmd.Flags().String("admin-ip", "", "restrict the write modes to these source IPs, comma separated")
	httpServeCmd.Flags().StringArray("auth-hash", nil, "USER:BCRYPT_HASH for Basic Auth, repeatable (hashed by the parent process)")
	httpServeCmd.Flags().String("ready-file", "", "write listen/port JSON here once the socket is bound, then delete on exit")
	httpServeCmd.Hidden = true
}

var httpCmd = &cobra.Command{
	Use:   "http",
	Short: "Serve a directory over HTTP(S) for quick file sharing",
	Long: `http runs a small static file server on the host (no container). Directories
render an nginx-style listing with a copy button for each file; files are served
with Range/HEAD support.

Servers are detached processes tracked under <base_dir>/http/servers/, so they
survive the terminal that started them. They do not start at boot unless you
enable autostart for that server name (` + "`pg autostart enable --http --name <server>`" + `);
otherwise run ` + "`pg http start`" + ` again after a reboot.

The default is 127.0.0.1:18080 serving the current directory. If the requested
port is busy the next free one is used automatically (up to 100 attempts), and
multiple servers may run at once. Without --auth the server is open to anyone
who can reach the port: keep the default loopback listener, or expose it only
on a trusted network. --auth USER:PASSWORD (repeatable), --auth-env VAR or
--auth-file FILE (an htpasswd file with bcrypt entries, as written by
` + "`pg http htpasswd USER`" + `) enables HTTP Basic Auth for the whole site;
credentials are stored as bcrypt hashes, never in plain text. The
/__pgcli_health probe stays reachable without credentials. Basic Auth sends
the password in clear text, so combine it with --tls on untrusted networks.
--tls alone encrypts traffic but does not authenticate clients. The server is
read-only by default;
--allow-delete adds a delete button to every row and accepts HTTP DELETE,
removing a directory together with everything in it,
--allow-upload adds an upload form and accepts multipart POST into the listed
directory, and --allow-dir adds a "new folder" form. With any of them, anyone
who can pass authentication can change files under --dir. Uploads are capped
at 1G per request by default; --max-upload changes the limit.

--admin-ip restricts the write modes to the listed source addresses (comma
separated, e.g. 192.0.2.10,192.0.2.11). Only the direct TCP peer address is
checked, so behind a reverse proxy every request appears to come from the
proxy and the option has no effect. Other sources still get the read-only
listing, without the forms or delete buttons, and receive 403 for write
requests. Reads are never restricted. The default is empty: no source
restriction, the write-mode flags alone decide.

Examples:
  pg http start
  pg http start --listen 0.0.0.0 --port 18080 --dir /srv/share
  pg http start --name docs --tls --dir ~/docs
  pg http start --allow-delete --dir /tmp/share
  pg http start --allow-upload --allow-dir --max-upload 512M --dir /tmp/share
  pg http start --allow-upload --admin-ip 192.0.2.10,192.0.2.11 --dir /tmp/share
  pg http start --auth alice:s3cret --auth-env PGCLI_HTTP_AUTH --dir /srv/share
  pg http htpasswd alice --file /srv/share.htpasswd
  pg http start --auth-file /srv/share.htpasswd --dir /srv/share
  pg http status
  pg http restart docs
  pg http stop docs
  pg http stop --all
  pg autostart enable --http --name docs
  pg autostart disable --http --name docs`,
}

var httpStartCmd = &cobra.Command{
	Use:   "start",
	Short: "Start a detached HTTP static file server",
	Args:  cobra.NoArgs,
	RunE:  runHTTPStart,
}

var httpStopCmd = &cobra.Command{
	Use:   "stop [NAME...]",
	Short: "Stop one or more pg http servers",
	RunE:  runHTTPStop,
}

var httpRestartCmd = &cobra.Command{
	Use:   "restart [NAME...]",
	Short: "Restart one or more pg http servers with their recorded settings",
	Long: `restart stops each server gracefully, then starts it again with the listen
address, directory, TLS certificate, write modes (delete/upload/mkdir), upload
size limit, admin-IP restriction, Basic Auth users (bcrypt hashes) and port
recorded in its state file.

If the original port was taken in the meantime, the next free port is used.
Generated certificates are renewed when they are close to expiry or no longer
cover the listen address.`,
	RunE: runHTTPRestart,
}

var httpStatusCmd = &cobra.Command{
	Use:   "status",
	Short: "List pg http servers and whether they are running",
	Args:  cobra.NoArgs,
	RunE:  runHTTPStatus,
}

var httpHtpasswdCmd = &cobra.Command{
	Use:   "htpasswd USER",
	Short: "Create or update a bcrypt entry in an htpasswd file for --auth-file",
	Long: `htpasswd adds USER to an htpasswd file used with ` + "`pg http start --auth-file`" + `,
or replaces the existing entry for that user. The file defaults to
<base_dir>/http/htpasswd and is written with mode 0600; comments and other
users already in the file are preserved.

The password is read interactively (prompted twice, no echo) or, when stdin
is not a terminal, as the first line from stdin:

  printf '%s\n' "$PASSWORD" | pg http htpasswd alice

Only bcrypt entries are written, and ` + "`--auth-file`" + ` only accepts bcrypt
entries (create files with 'htpasswd -B' if you use Apache's tool).`,
	Args: cobra.ExactArgs(1),
	RunE: runHTTPHtpasswd,
}

var httpServeCmd = &cobra.Command{
	Use:    "serve",
	Short:  "Run the HTTP server in the foreground (internal)",
	Args:   cobra.NoArgs,
	RunE:   runHTTPServe,
	Hidden: true,
}

type httpServerState struct {
	Name           string            `json:"name"`
	PID            int               `json:"pid"`
	Port           int               `json:"port"`
	Listen         string            `json:"listen"`
	Dir            string            `json:"dir"`
	TLS            bool              `json:"tls"`
	CertFile       string            `json:"cert_file,omitempty"`
	KeyFile        string            `json:"key_file,omitempty"`
	AllowDelete    bool              `json:"allow_delete,omitempty"`
	AllowUpload    bool              `json:"allow_upload,omitempty"`
	AllowDir       bool              `json:"allow_dir,omitempty"`
	MaxUploadBytes int64             `json:"max_upload_bytes,omitempty"`
	AdminIPs       []string          `json:"admin_ips,omitempty"`
	Auth           map[string]string `json:"auth,omitempty"`
	LogFile        string            `json:"log_file"`
	StartedAt      time.Time         `json:"started_at"`
}

// httpLaunchOptions are the settings for one `pg http serve` child.
type httpLaunchOptions struct {
	Self           string
	Name           string
	Listen         string
	Port           int
	Dir            string
	CertFile       string
	KeyFile        string
	TLS            bool
	AllowDelete    bool
	AllowUpload    bool
	AllowDir       bool
	MaxUploadBytes int64
	AdminIPs       []netip.Addr
	AuthHashes     map[string]string
	LogPath        string
	ReadyFile      string
}

type httpReady struct {
	Listen string `json:"listen"`
	Port   int    `json:"port"`
}

// httpBaseDir is the same base as the rest of pgcli: base_dir from pg.yaml
// when it exists, the default config dir otherwise. pg http works without a
// config file.
func httpBaseDir() string {
	path := cfgPath
	if path == "" {
		path = platform.DefaultConfigPath()
	}
	if c, err := config.Load(path); err == nil {
		return httpBaseDirFrom(c)
	}
	return platform.DefaultConfigDir()
}

// httpBaseDirFrom resolves the base dir from an already loaded config, for
// callers that must not depend on the global cfgPath (the boot service).
func httpBaseDirFrom(c *config.Config) string {
	if c != nil && c.BaseDir != "" {
		return c.BaseDir
	}
	return platform.DefaultConfigDir()
}

func httpServersDir(base string) string {
	return filepath.Join(base, "http", "servers")
}

// httpAutostartNames returns the pg http servers marked autostart in the
// config. A missing config (or one without an http section) yields an empty
// set: pg http keeps working without pg.yaml.
func httpAutostartNames() map[string]bool {
	out := map[string]bool{}
	path := cfgPath
	if path == "" {
		path = platform.DefaultConfigPath()
	}
	c, err := config.Load(path)
	if err != nil {
		return out
	}
	for name, hc := range c.HTTP {
		if hc.Autostart {
			out[name] = true
		}
	}
	return out
}

func validHTTPName(name string) bool {
	if name == "" || name == "." || name == ".." {
		return false
	}
	for _, r := range name {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_', r == '.':
		default:
			return false
		}
	}
	return true
}

func writeHTTPState(serversDir string, st httpServerState) error {
	data, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	final := filepath.Join(serversDir, st.Name+".json")
	tmp := final + ".tmp"
	// The state file holds bcrypt hashes; keep it private like a credential
	// file.
	if err := os.WriteFile(tmp, append(data, '\n'), 0600); err != nil {
		return err
	}
	return os.Rename(tmp, final)
}

func readHTTPState(path string) (*httpServerState, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var st httpServerState
	if err := json.Unmarshal(data, &st); err != nil {
		return nil, fmt.Errorf("parsing %s: %w", path, err)
	}
	return &st, nil
}

// loadHTTPStates returns every state file, sorted by name. Broken files are
// skipped rather than failing the whole listing.
func loadHTTPStates(serversDir string) []httpServerState {
	entries, err := os.ReadDir(serversDir)
	if err != nil {
		return nil
	}
	var out []httpServerState
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		st, err := readHTTPState(filepath.Join(serversDir, e.Name()))
		if err != nil || st.Name == "" || st.PID == 0 {
			continue
		}
		out = append(out, *st)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// httpServerAlive reports whether the recorded process still exists. On Linux
// the cmdline must still contain "http", "serve" and the server name, so a
// recycled pid running something else is treated as stale.
func httpServerAlive(st *httpServerState) bool {
	p, err := os.FindProcess(st.PID)
	if err != nil {
		return false
	}
	if err := p.Signal(syscall.Signal(0)); err != nil {
		return false
	}
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", st.PID))
	if err != nil {
		return true
	}
	cmdline := strings.ReplaceAll(string(data), "\x00", " ")
	return strings.Contains(cmdline, "http") &&
		strings.Contains(cmdline, "serve") &&
		strings.Contains(cmdline, st.Name)
}

func uniqueHTTPName(base string, states []httpServerState) string {
	live := map[string]bool{}
	for _, st := range states {
		if httpServerAlive(&st) {
			live[st.Name] = true
		}
	}
	if !live[base] {
		return base
	}
	for i := 2; ; i++ {
		candidate := fmt.Sprintf("%s-%d", base, i)
		if !live[candidate] {
			return candidate
		}
	}
}

func httpURL(st *httpServerState) string {
	scheme := "http"
	if st.TLS {
		scheme = "https"
	}
	host := st.Listen
	if host == "" {
		host = httpDefaultListen
	}
	return scheme + "://" + net.JoinHostPort(host, strconv.Itoa(st.Port)) + "/"
}

func runHTTPStart(cmd *cobra.Command, _ []string) error {
	port, _ := cmd.Flags().GetInt("port")
	if port <= 0 {
		port = httpDefaultPort
	}
	listen, _ := cmd.Flags().GetString("listen")
	if listen == "" {
		listen = httpDefaultListen
	}
	dir, _ := cmd.Flags().GetString("dir")
	name, _ := cmd.Flags().GetString("name")
	tlsEnabled, _ := cmd.Flags().GetBool("tls")
	certFile, _ := cmd.Flags().GetString("tls-cert")
	keyFile, _ := cmd.Flags().GetString("tls-key")
	allowDelete, _ := cmd.Flags().GetBool("allow-delete")
	allowUpload, _ := cmd.Flags().GetBool("allow-upload")
	allowDir, _ := cmd.Flags().GetBool("allow-dir")
	maxUploadStr, _ := cmd.Flags().GetString("max-upload")
	maxUpload, err := parseRAM(maxUploadStr)
	if err != nil {
		return fmt.Errorf("--max-upload: %w", err)
	}
	adminIPStr, _ := cmd.Flags().GetString("admin-ip")
	adminIPs, err := parseAdminIPs(adminIPStr)
	if err != nil {
		return fmt.Errorf("--admin-ip: %w", err)
	}
	authEntries, _ := cmd.Flags().GetStringArray("auth")
	authEnvVars, _ := cmd.Flags().GetStringArray("auth-env")
	authFiles, _ := cmd.Flags().GetStringArray("auth-file")
	authFlags, err := parseAuthEntries(authEntries)
	if err != nil {
		return err
	}
	authEnv, err := parseAuthEnv(authEnvVars)
	if err != nil {
		return err
	}
	authFile, err := parseAuthFile(authFiles)
	if err != nil {
		return err
	}
	authHashes, err := mergeAuth(authFlags, authEnv, authFile)
	if err != nil {
		return err
	}

	if (certFile == "") != (keyFile == "") {
		return fmt.Errorf("--tls-cert and --tls-key must be set together")
	}
	if certFile != "" {
		tlsEnabled = true
	}

	absDir, err := filepath.Abs(dir)
	if err != nil {
		return fmt.Errorf("resolving --dir: %w", err)
	}
	info, err := os.Stat(absDir)
	if err != nil {
		return fmt.Errorf("--dir %s: %w", dir, err)
	}
	if !info.IsDir() {
		return fmt.Errorf("--dir %s is not a directory", dir)
	}

	base := httpBaseDir()
	serversDir := httpServersDir(base)
	if err := os.MkdirAll(serversDir, 0755); err != nil {
		return fmt.Errorf("creating state dir: %w", err)
	}

	states := loadHTTPStates(serversDir)
	if name == "" {
		name = fmt.Sprintf("http-%d", port)
	}
	if !validHTTPName(name) {
		return fmt.Errorf("invalid --name %q: use letters, digits, '.', '_' or '-'", name)
	}
	name = uniqueHTTPName(name, states)

	var certPath, keyPath string
	var certNotAfter time.Time
	if tlsEnabled {
		if certFile != "" {
			certPath, keyPath = certFile, keyFile
			certNotAfter, err = validateHTTPCertPair(certPath, keyPath)
			if err != nil {
				return err
			}
		} else {
			tlsDir := filepath.Join(base, "http", "tls", name)
			certPath, keyPath, certNotAfter, err = ensureHTTPCert(tlsDir, httpCertHosts(listen))
			if err != nil {
				return fmt.Errorf("preparing TLS certificate: %w", err)
			}
		}
	}

	self, err := os.Executable()
	if err != nil {
		return fmt.Errorf("locating the pg executable: %w", err)
	}
	logPath := filepath.Join(serversDir, name+".log")
	readyFile := filepath.Join(serversDir, name+".ready")

	startPort := port
	for p := startPort; p < startPort+httpPortTries; p++ {
		st, err := launchHTTPServer(httpLaunchOptions{
			Self:           self,
			Name:           name,
			Listen:         listen,
			Port:           p,
			Dir:            absDir,
			CertFile:       certPath,
			KeyFile:        keyPath,
			TLS:            tlsEnabled,
			AllowDelete:    allowDelete,
			AllowUpload:    allowUpload,
			AllowDir:       allowDir,
			MaxUploadBytes: maxUpload,
			AdminIPs:       adminIPs,
			AuthHashes:     authHashes,
			LogPath:        logPath,
			ReadyFile:      readyFile,
		})
		if err != nil {
			return err
		}
		if st == nil {
			continue // port busy; try the next one
		}
		if st.Port != startPort {
			fmt.Printf("  [!] port %d is in use, using %d\n", startPort, st.Port)
		}
		if err := writeHTTPState(serversDir, *st); err != nil {
			_ = syscall.Kill(st.PID, syscall.SIGTERM)
			return fmt.Errorf("writing state file: %w", err)
		}
		syncHTTPAutostartEntry(st)
		printHTTPStarted(st, certNotAfter)
		return nil
	}
	return fmt.Errorf("no free port in %d..%d", startPort, startPort+httpPortTries-1)
}

// launchHTTPServer forks `pg http serve` for one port. A nil state with a nil
// error means the child exited before binding (port taken); the caller tries
// the next port.
func launchHTTPServer(opts httpLaunchOptions) (*httpServerState, error) {
	_ = os.Remove(opts.ReadyFile)
	logFile, err := os.OpenFile(opts.LogPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
	if err != nil {
		return nil, fmt.Errorf("opening log %s: %w", opts.LogPath, err)
	}
	defer logFile.Close()

	maxUpload := opts.MaxUploadBytes
	if maxUpload <= 0 {
		maxUpload = httpd.DefaultMaxUploadBytes
	}
	args := []string{
		"http", "serve",
		"--name", opts.Name,
		"--listen", opts.Listen,
		"--port", strconv.Itoa(opts.Port),
		"--dir", opts.Dir,
		"--max-upload", strconv.FormatInt(maxUpload, 10),
		"--ready-file", opts.ReadyFile,
	}
	if opts.TLS {
		args = append(args, "--tls-cert", opts.CertFile, "--tls-key", opts.KeyFile)
	}
	if opts.AllowDelete {
		args = append(args, "--allow-delete")
	}
	if opts.AllowUpload {
		args = append(args, "--allow-upload")
	}
	if opts.AllowDir {
		args = append(args, "--allow-dir")
	}
	if len(opts.AdminIPs) > 0 {
		args = append(args, "--admin-ip", strings.Join(adminIPStrings(opts.AdminIPs), ","))
	}
	args = append(args, authHashArgs(opts.AuthHashes)...)

	child := exec.Command(opts.Self, args...)
	child.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	child.Stdout = logFile
	child.Stderr = logFile
	child.Env = append(os.Environ(), "NO_COLOR=1")
	if err := child.Start(); err != nil {
		return nil, fmt.Errorf("starting http server: %w", err)
	}
	exited := make(chan error, 1)
	go func() { exited <- child.Wait() }()

	deadline := time.NewTimer(httpReadyTimeout)
	defer deadline.Stop()
	poll := time.NewTicker(50 * time.Millisecond)
	defer poll.Stop()

	for {
		select {
		case <-exited:
			_ = os.Remove(opts.ReadyFile)
			return nil, nil
		case <-deadline.C:
			_ = child.Process.Kill()
			<-exited
			_ = os.Remove(opts.ReadyFile)
			return nil, fmt.Errorf("http server did not become ready within %s (see %s)", httpReadyTimeout, opts.LogPath)
		case <-poll.C:
			data, err := os.ReadFile(opts.ReadyFile)
			if err != nil || len(data) == 0 {
				continue
			}
			var ready httpReady
			if err := json.Unmarshal(data, &ready); err != nil || ready.Port == 0 {
				continue
			}
			_ = os.Remove(opts.ReadyFile)
			return &httpServerState{
				Name:           opts.Name,
				PID:            child.Process.Pid,
				Port:           ready.Port,
				Listen:         ready.Listen,
				Dir:            opts.Dir,
				TLS:            opts.TLS,
				CertFile:       opts.CertFile,
				KeyFile:        opts.KeyFile,
				AllowDelete:    opts.AllowDelete,
				AllowUpload:    opts.AllowUpload,
				AllowDir:       opts.AllowDir,
				MaxUploadBytes: maxUpload,
				AdminIPs:       adminIPStrings(opts.AdminIPs),
				Auth:           cloneAuthMap(opts.AuthHashes),
				LogFile:        opts.LogPath,
				StartedAt:      time.Now(),
			}, nil
		}
	}
}

func printHTTPStarted(st *httpServerState, certNotAfter time.Time) {
	fmt.Println()
	fmt.Printf("✓ HTTP server started: %s\n", st.Name)
	fmt.Printf("  URL:  %s\n", httpURL(st))
	fmt.Printf("  Dir:  %s\n", st.Dir)
	fmt.Printf("  PID:  %d\n", st.PID)
	fmt.Printf("  Log:  %s\n", st.LogFile)
	if st.AllowDelete {
		fmt.Printf("  Del:  enabled (--allow-delete)\n")
	}
	if st.AllowUpload {
		maxUp := st.MaxUploadBytes
		if maxUp <= 0 {
			maxUp = httpd.DefaultMaxUploadBytes
		}
		fmt.Printf("  Up:   enabled (--allow-upload, max %s per request)\n", formatUploadLimit(maxUp))
	}
	if st.AllowDir {
		fmt.Printf("  Mkdir: enabled (--allow-dir)\n")
	}
	if len(st.AdminIPs) > 0 {
		fmt.Printf("  Admin: writes restricted to %s (--admin-ip)\n", strings.Join(st.AdminIPs, ","))
	}
	if len(st.Auth) > 0 {
		fmt.Printf("  Auth: basic (users: %s)\n", authUserList(st.Auth))
	}
	if len(st.Auth) == 0 && (st.AllowDelete || st.AllowUpload || st.AllowDir) && !httpListenLoopback(st.Listen) {
		fmt.Printf("  [!] file changes have no authentication: anyone who can reach %s can modify files under %s\n", httpURL(st), st.Dir)
	}
	if len(st.Auth) > 0 && !st.TLS && !httpListenLoopback(st.Listen) {
		fmt.Printf("  [!] Basic Auth without --tls sends passwords in clear text over the network\n")
	}
	if st.TLS {
		if certNotAfter.IsZero() {
			certNotAfter = certExpiry(st.CertFile)
		}
		fmt.Printf("  TLS:  cert %s (expires %s)\n", st.CertFile, certNotAfter.Format("2006-01-02"))
	}
	fmt.Println()
	fmt.Printf("  Stop with: pg http stop %s\n", st.Name)
}

func formatUploadLimit(b int64) string {
	switch {
	case b%(1<<30) == 0:
		return fmt.Sprintf("%dGiB", b>>30)
	case b%(1<<20) == 0:
		return fmt.Sprintf("%dMiB", b>>20)
	default:
		return fmt.Sprintf("%dB", b)
	}
}

// parseAdminIPs splits a comma-separated --admin-ip value. An empty value
// means no source restriction. IPv4-mapped IPv6 forms are unmapped so they
// compare equal to the plain IPv4 address; duplicates are dropped.
func parseAdminIPs(s string) ([]netip.Addr, error) {
	if strings.TrimSpace(s) == "" {
		return nil, nil
	}
	var out []netip.Addr
	seen := map[netip.Addr]bool{}
	for _, part := range strings.Split(s, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			return nil, fmt.Errorf("empty entry in %q", s)
		}
		ip, err := netip.ParseAddr(part)
		if err != nil {
			return nil, fmt.Errorf("%q is not an IP address", part)
		}
		ip = ip.Unmap()
		if seen[ip] {
			continue
		}
		seen[ip] = true
		out = append(out, ip)
	}
	return out, nil
}

func adminIPStrings(ips []netip.Addr) []string {
	if len(ips) == 0 {
		return nil
	}
	out := make([]string, len(ips))
	for i, ip := range ips {
		out[i] = ip.Unmap().String()
	}
	return out
}

// parseAuthEntries turns --auth USER:PASSWORD values into bcrypt hashes. Only
// the hashes leave this process: the child command and the state file never
// see a plain-text password.
func parseAuthEntries(entries []string) (map[string]string, error) {
	return parseAuthPairs("--auth", entries)
}

// parseAuthEnv reads credentials from the environment variables named by
// --auth-env; each value has the same USER:PASSWORD form as --auth.
func parseAuthEnv(names []string) (map[string]string, error) {
	if len(names) == 0 {
		return nil, nil
	}
	entries := make([]string, 0, len(names))
	for _, name := range names {
		val, ok := os.LookupEnv(name)
		if !ok || strings.TrimSpace(val) == "" {
			return nil, fmt.Errorf("--auth-env %s: variable is not set or empty", name)
		}
		entries = append(entries, val)
	}
	return parseAuthPairs("--auth-env", entries)
}

func parseAuthPairs(flagName string, entries []string) (map[string]string, error) {
	if len(entries) == 0 {
		return nil, nil
	}
	out := make(map[string]string, len(entries))
	for _, entry := range entries {
		user, pass, ok := strings.Cut(entry, ":")
		if !ok {
			return nil, fmt.Errorf("%s: %q does not have the USER:PASSWORD form", flagName, entry)
		}
		if user == "" {
			return nil, fmt.Errorf("%s: user name is empty", flagName)
		}
		if pass == "" {
			return nil, fmt.Errorf("%s user %q: password is empty", flagName, user)
		}
		if _, dup := out[user]; dup {
			return nil, fmt.Errorf("%s: user %q is listed more than once", flagName, user)
		}
		hash, err := bcrypt.GenerateFromPassword([]byte(pass), bcrypt.DefaultCost)
		if err != nil {
			if errors.Is(err, bcrypt.ErrPasswordTooLong) {
				return nil, fmt.Errorf("%s user %q: password exceeds the 72-byte bcrypt limit", flagName, user)
			}
			return nil, fmt.Errorf("%s user %q: %w", flagName, user, err)
		}
		out[user] = string(hash)
	}
	return out, nil
}

// parseAuthFile reads the htpasswd-formatted files named by --auth-file. Only
// bcrypt entries are accepted; blank lines and lines starting with '#' are
// ignored.
func parseAuthFile(paths []string) (map[string]string, error) {
	if len(paths) == 0 {
		return nil, nil
	}
	out := make(map[string]string)
	for _, path := range paths {
		data, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("--auth-file: %w", err)
		}
		for i, line := range strings.Split(string(data), "\n") {
			line = strings.TrimSpace(line)
			if line == "" || strings.HasPrefix(line, "#") {
				continue
			}
			user, hash, ok := strings.Cut(line, ":")
			if !ok || user == "" {
				return nil, fmt.Errorf("%s:%d: expected USER:BCRYPT_HASH", path, i+1)
			}
			if !isBcryptHash(hash) {
				return nil, fmt.Errorf("%s:%d: user %q: only bcrypt entries are supported (create the file with 'pg http htpasswd' or 'htpasswd -B')", path, i+1, user)
			}
			if _, dup := out[user]; dup {
				return nil, fmt.Errorf("%s:%d: user %q is listed more than once", path, i+1, user)
			}
			out[user] = hash
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("--auth-file: no users found (blank lines and '#' comments are ignored)")
	}
	return out, nil
}

func isBcryptHash(hash string) bool {
	return strings.HasPrefix(hash, "$2")
}

// mergeAuth combines users from --auth, --auth-env and --auth-file, rejecting
// a username that appears in more than one source.
func mergeAuth(sources ...map[string]string) (map[string]string, error) {
	var total int
	for _, src := range sources {
		total += len(src)
	}
	if total == 0 {
		return nil, nil
	}
	out := make(map[string]string, total)
	for _, src := range sources {
		for user, hash := range src {
			if _, dup := out[user]; dup {
				return nil, fmt.Errorf("auth user %q is configured more than once (check --auth, --auth-env and --auth-file)", user)
			}
			out[user] = hash
		}
	}
	return out, nil
}

// parseAuthHashes parses USER:BCRYPT_HASH values for the internal serve
// command, where only hashes are available.
func parseAuthHashes(entries []string) (map[string]string, error) {
	if len(entries) == 0 {
		return nil, nil
	}
	out := make(map[string]string, len(entries))
	for _, entry := range entries {
		user, hash, ok := strings.Cut(entry, ":")
		if !ok || user == "" || !isBcryptHash(hash) {
			return nil, fmt.Errorf("--auth-hash: %q is not in USER:BCRYPT_HASH form", entry)
		}
		if _, dup := out[user]; dup {
			return nil, fmt.Errorf("--auth-hash: user %q is listed more than once", user)
		}
		out[user] = hash
	}
	return out, nil
}

// authHashArgs renders the child's --auth-hash arguments in a stable order.
func authHashArgs(hashes map[string]string) []string {
	if len(hashes) == 0 {
		return nil
	}
	users := make([]string, 0, len(hashes))
	for user := range hashes {
		users = append(users, user)
	}
	sort.Strings(users)
	out := make([]string, 0, 2*len(users))
	for _, user := range users {
		out = append(out, "--auth-hash", user+":"+hashes[user])
	}
	return out
}

func authUserList(hashes map[string]string) string {
	users := make([]string, 0, len(hashes))
	for user := range hashes {
		users = append(users, user)
	}
	sort.Strings(users)
	return strings.Join(users, ",")
}

func cloneAuthMap(in map[string]string) map[string]string {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]string, len(in))
	maps.Copy(out, in)
	return out
}

// httpListenLoopback reports whether a listen address only accepts local
// clients. A host name other than localhost cannot be classified, so it is
// treated as reachable from the network.
func httpListenLoopback(listen string) bool {
	if listen == "" || listen == "localhost" {
		return true
	}
	ip := net.ParseIP(strings.Trim(listen, "[]"))
	return ip != nil && ip.IsLoopback()
}

func certExpiry(path string) time.Time {
	data, err := os.ReadFile(path)
	if err != nil {
		return time.Time{}
	}
	blk, _ := pem.Decode(data)
	if blk == nil {
		return time.Time{}
	}
	cert, err := x509.ParseCertificate(blk.Bytes)
	if err != nil {
		return time.Time{}
	}
	return cert.NotAfter
}

func runHTTPStop(cmd *cobra.Command, args []string) error {
	all, _ := cmd.Flags().GetBool("all")
	grace, _ := cmd.Flags().GetDuration("timeout")
	if grace <= 0 {
		grace = httpStopGrace
	}
	base := httpBaseDir()
	serversDir := httpServersDir(base)
	states := loadHTTPStates(serversDir)
	if len(states) == 0 {
		fmt.Println("No pg http servers configured.")
		return nil
	}

	autos := httpAutostartNames()
	for _, st := range selectHTTPTargets(states, args, all) {
		if err := stopHTTPServer(serversDir, &st, grace); err != nil {
			return err
		}
		if autos[st.Name] {
			fmt.Printf("  [!] %q is marked autostart: it will start again at the next boot\n", st.Name)
			fmt.Printf("      Opt out with: pg autostart disable --http --name %s\n", st.Name)
		}
	}
	return nil
}

// selectHTTPTargets resolves names against the recorded servers; no names (or
// --all) selects every server, mirroring stop.
func selectHTTPTargets(states []httpServerState, names []string, all bool) []httpServerState {
	byName := make(map[string]httpServerState, len(states))
	for _, st := range states {
		byName[st.Name] = st
	}
	if all || len(names) == 0 {
		return states
	}
	var targets []httpServerState
	for _, n := range names {
		st, ok := byName[n]
		if !ok {
			fmt.Printf("  [!] no pg http server named %q\n", n)
			continue
		}
		targets = append(targets, st)
	}
	return targets
}

func stopHTTPServer(serversDir string, st *httpServerState, grace time.Duration) error {
	statePath := filepath.Join(serversDir, st.Name+".json")
	readyPath := filepath.Join(serversDir, st.Name+".ready")
	if !httpServerAlive(st) {
		os.Remove(statePath)
		os.Remove(readyPath)
		fmt.Printf("  [!] %s (pid %d) was not running — cleaned up its state\n", st.Name, st.PID)
		return nil
	}
	fmt.Printf("-> Stopping %s (pid %d)...\n", st.Name, st.PID)
	if err := syscall.Kill(st.PID, syscall.SIGTERM); err != nil && !errors.Is(err, syscall.ESRCH) {
		return fmt.Errorf("stopping %s: %w", st.Name, err)
	}
	deadline := time.Now().Add(grace)
	for httpServerAlive(st) && time.Now().Before(deadline) {
		time.Sleep(100 * time.Millisecond)
	}
	if httpServerAlive(st) {
		_ = syscall.Kill(st.PID, syscall.SIGKILL)
		time.Sleep(100 * time.Millisecond)
	}
	os.Remove(statePath)
	os.Remove(readyPath)
	fmt.Printf("✓ %s stopped\n", st.Name)
	return nil
}

func runHTTPRestart(cmd *cobra.Command, args []string) error {
	all, _ := cmd.Flags().GetBool("all")
	grace, _ := cmd.Flags().GetDuration("timeout")
	if grace <= 0 {
		grace = httpStopGrace
	}
	base := httpBaseDir()
	serversDir := httpServersDir(base)
	states := loadHTTPStates(serversDir)
	if len(states) == 0 {
		fmt.Println("No pg http servers configured.")
		return nil
	}

	for _, st := range selectHTTPTargets(states, args, all) {
		if err := stopHTTPServer(serversDir, &st, grace); err != nil {
			return err
		}
		newSt, certNotAfter, err := relaunchHTTPServer(base, st)
		if err != nil {
			return err
		}
		syncHTTPAutostartEntry(newSt)
		printHTTPStarted(newSt, certNotAfter)
	}
	return nil
}

// relaunchHTTPServer starts a stopped server from its recorded state. TLS
// material is re-validated (generated certificates are renewed when needed)
// before the child is launched.
func relaunchHTTPServer(base string, st httpServerState) (*httpServerState, time.Time, error) {
	info, err := os.Stat(st.Dir)
	if err != nil {
		return nil, time.Time{}, fmt.Errorf("--dir %s: %w", st.Dir, err)
	}
	if !info.IsDir() {
		return nil, time.Time{}, fmt.Errorf("--dir %s is not a directory", st.Dir)
	}
	listen := st.Listen
	if listen == "" {
		listen = httpDefaultListen
	}
	port := st.Port
	if port <= 0 {
		port = httpDefaultPort
	}

	serversDir := httpServersDir(base)
	certPath, keyPath := st.CertFile, st.KeyFile
	var certNotAfter time.Time
	if st.TLS {
		genDir := filepath.Join(base, "http", "tls", st.Name)
		if certPath == "" || filepath.Clean(filepath.Dir(certPath)) == filepath.Clean(genDir) {
			certPath, keyPath, certNotAfter, err = ensureHTTPCert(genDir, httpCertHosts(listen))
			if err != nil {
				return nil, time.Time{}, fmt.Errorf("preparing TLS certificate: %w", err)
			}
		} else {
			certNotAfter, err = validateHTTPCertPair(certPath, keyPath)
			if err != nil {
				return nil, time.Time{}, err
			}
		}
	}

	self, err := os.Executable()
	if err != nil {
		return nil, time.Time{}, fmt.Errorf("locating the pg executable: %w", err)
	}
	adminIPs, err := parseAdminIPs(strings.Join(st.AdminIPs, ","))
	if err != nil {
		return nil, time.Time{}, fmt.Errorf("server %q state: admin IPs: %w", st.Name, err)
	}
	logPath := filepath.Join(serversDir, st.Name+".log")
	readyFile := filepath.Join(serversDir, st.Name+".ready")
	for p := port; p < port+httpPortTries; p++ {
		newSt, err := launchHTTPServer(httpLaunchOptions{
			Self:           self,
			Name:           st.Name,
			Listen:         listen,
			Port:           p,
			Dir:            st.Dir,
			CertFile:       certPath,
			KeyFile:        keyPath,
			TLS:            st.TLS,
			AllowDelete:    st.AllowDelete,
			AllowUpload:    st.AllowUpload,
			AllowDir:       st.AllowDir,
			MaxUploadBytes: st.MaxUploadBytes,
			AdminIPs:       adminIPs,
			AuthHashes:     cloneAuthMap(st.Auth),
			LogPath:        logPath,
			ReadyFile:      readyFile,
		})
		if err != nil {
			return nil, time.Time{}, err
		}
		if newSt == nil {
			continue // port busy; try the next one
		}
		if newSt.Port != port {
			fmt.Printf("  [!] port %d is in use, using %d\n", port, newSt.Port)
		}
		if err := writeHTTPState(serversDir, *newSt); err != nil {
			_ = syscall.Kill(newSt.PID, syscall.SIGTERM)
			return nil, time.Time{}, fmt.Errorf("writing state file: %w", err)
		}
		return newSt, certNotAfter, nil
	}
	return nil, time.Time{}, fmt.Errorf("no free port in %d..%d", port, port+httpPortTries-1)
}

// httpConfigFromState turns a server state file into the pg.yaml snapshot used
// by the boot service. Autostart is left to the caller.
func httpConfigFromState(st *httpServerState) config.HTTPServerConfig {
	return config.HTTPServerConfig{
		Dir:            st.Dir,
		Listen:         st.Listen,
		Port:           st.Port,
		TLS:            st.TLS,
		CertFile:       st.CertFile,
		KeyFile:        st.KeyFile,
		AllowDelete:    st.AllowDelete,
		AllowUpload:    st.AllowUpload,
		AllowDir:       st.AllowDir,
		MaxUploadBytes: st.MaxUploadBytes,
		AdminIPs:       append([]string(nil), st.AdminIPs...),
		Auth:           cloneAuthMap(st.Auth),
	}
}

// syncHTTPAutostartEntry refreshes the pg.yaml snapshot used by the boot
// service when this server has an autostart entry. Servers without an entry
// are left alone; pg http keeps working without a config file.
func syncHTTPAutostartEntry(st *httpServerState) {
	path := cfgPath
	if path == "" {
		path = platform.DefaultConfigPath()
	}
	if _, err := os.Stat(path); err != nil {
		return
	}
	c, err := config.Load(path)
	if err != nil {
		fmt.Printf("  [!] could not refresh autostart settings for %s: %v\n", st.Name, err)
		return
	}
	hc, ok := c.HTTP[st.Name]
	if !ok {
		return
	}
	updated := httpConfigFromState(st)
	updated.Autostart = hc.Autostart
	c.HTTP[st.Name] = updated
	if err := c.Save(path); err != nil {
		fmt.Printf("  [!] could not refresh autostart settings for %s: %v\n", st.Name, err)
	}
}

// startAutostartHTTPServers relaunches pg http servers whose pg.yaml entry has
// autostart enabled. Invoked by the boot service via `pg start --autostart`.
func startAutostartHTTPServers(c *config.Config) error {
	var names []string
	for name, hc := range c.HTTP {
		if hc.Autostart {
			names = append(names, name)
		}
	}
	if len(names) == 0 {
		return nil
	}
	sort.Strings(names)

	base := httpBaseDirFrom(c)
	serversDir := httpServersDir(base)
	running := map[string]bool{}
	for _, st := range loadHTTPStates(serversDir) {
		if httpServerAlive(&st) {
			running[st.Name] = true
		}
	}

	var firstErr error
	for _, name := range names {
		hc := c.HTTP[name]
		if running[name] {
			fmt.Printf("  [OK] http server %q already running (autostart)\n", name)
			continue
		}
		st := httpServerState{
			Name:           name,
			Listen:         hc.Listen,
			Port:           hc.Port,
			Dir:            hc.Dir,
			TLS:            hc.TLS,
			CertFile:       hc.CertFile,
			KeyFile:        hc.KeyFile,
			AllowDelete:    hc.AllowDelete,
			AllowUpload:    hc.AllowUpload,
			AllowDir:       hc.AllowDir,
			MaxUploadBytes: hc.MaxUploadBytes,
			AdminIPs:       append([]string(nil), hc.AdminIPs...),
			Auth:           cloneAuthMap(hc.Auth),
		}
		fmt.Printf("-> Starting http server %q (autostart)...\n", name)
		newSt, _, err := relaunchHTTPServer(base, st)
		if err != nil {
			fmt.Printf("  [X] http server %q: %v\n", name, err)
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		fmt.Printf("  [OK] http server %q running at %s\n", name, httpURL(newSt))
	}
	return firstErr
}

func runHTTPStatus(cmd *cobra.Command, _ []string) error {
	base := httpBaseDir()
	states := loadHTTPStates(httpServersDir(base))
	if len(states) == 0 {
		fmt.Println("No pg http servers configured.")
		return nil
	}
	autos := httpAutostartNames()
	onOff := func(on bool) string {
		if on {
			return "enabled"
		}
		return "-"
	}
	for i, st := range states {
		if i > 0 {
			fmt.Println()
		}
		status := "running"
		if !httpServerAlive(&st) {
			status = "stale"
		}
		auto := "-"
		if autos[st.Name] {
			auto = "enabled"
		}
		auth := "-"
		if len(st.Auth) > 0 {
			auth = authUserList(st.Auth)
		}
		admin := "all"
		if len(st.AdminIPs) > 0 {
			admin = strings.Join(st.AdminIPs, ",")
		}
		fmt.Printf("  Name:      %s\n", st.Name)
		fmt.Printf("  PID:       %d\n", st.PID)
		fmt.Printf("  Status:    %s\n", status)
		fmt.Printf("  URL:       %s\n", httpURL(&st))
		fmt.Printf("  Dir:       %s\n", st.Dir)
		fmt.Printf("  Autostart: %s\n", auto)
		fmt.Printf("  Delete:    %s\n", onOff(st.AllowDelete))
		fmt.Printf("  Upload:    %s\n", onOff(st.AllowUpload))
		fmt.Printf("  Mkdir:     %s\n", onOff(st.AllowDir))
		fmt.Printf("  Auth:      %s\n", auth)
		fmt.Printf("  Admin:     %s\n", admin)
	}
	return nil
}

func runHTTPHtpasswd(cmd *cobra.Command, args []string) error {
	user := args[0]
	if strings.HasPrefix(user, "#") || strings.ContainsAny(user, ":\r\n") {
		return fmt.Errorf("user name %q must not contain ':' or line breaks, or start with '#'", user)
	}
	file, _ := cmd.Flags().GetString("file")
	if file == "" {
		file = filepath.Join(httpBaseDir(), "http", "htpasswd")
	}
	absFile, err := filepath.Abs(file)
	if err != nil {
		return err
	}
	pass, err := readHtpasswdPassword(cmd)
	if err != nil {
		return err
	}
	if len(pass) > 72 {
		return fmt.Errorf("password exceeds the 72-byte bcrypt limit")
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(pass), bcrypt.DefaultCost)
	if err != nil {
		return err
	}
	replaced, err := upsertHtpasswd(absFile, user, string(hash))
	if err != nil {
		return err
	}
	verb := "added"
	if replaced {
		verb = "updated"
	}
	fmt.Printf("✓ %s %q in %s\n", verb, user, absFile)
	return nil
}

// readHtpasswdPassword prompts twice with hidden input on a terminal, or
// reads one line from stdin when it is not a terminal.
func readHtpasswdPassword(cmd *cobra.Command) (string, error) {
	fd := int(os.Stdin.Fd())
	if term.IsTerminal(fd) {
		fmt.Fprint(cmd.ErrOrStderr(), "Password: ")
		first, err := term.ReadPassword(fd)
		fmt.Fprintln(cmd.ErrOrStderr())
		if err != nil {
			return "", err
		}
		fmt.Fprint(cmd.ErrOrStderr(), "Confirm password: ")
		second, err := term.ReadPassword(fd)
		fmt.Fprintln(cmd.ErrOrStderr())
		if err != nil {
			return "", err
		}
		if string(first) != string(second) {
			return "", fmt.Errorf("passwords do not match")
		}
		if len(first) == 0 {
			return "", fmt.Errorf("password is empty")
		}
		return string(first), nil
	}
	line, err := bufio.NewReader(os.Stdin).ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return "", err
	}
	pass := strings.TrimRight(line, "\r\n")
	if pass == "" {
		return "", fmt.Errorf("password is empty (write it as one line to stdin)")
	}
	return pass, nil
}

// upsertHtpasswd writes user:hash into path, replacing existing entries for
// the same user and preserving every other line. The file is written
// atomically with mode 0600.
func upsertHtpasswd(path, user, hash string) (bool, error) {
	entry := user + ":" + hash
	var lines []string
	replaced := false
	data, err := os.ReadFile(path)
	switch {
	case err == nil:
		trimmed := strings.TrimRight(string(data), "\r\n")
		if trimmed != "" {
			lines = strings.Split(trimmed, "\n")
		}
		for i, line := range lines {
			name, _, ok := strings.Cut(strings.TrimSpace(line), ":")
			if !ok || strings.HasPrefix(strings.TrimSpace(line), "#") || name != user {
				continue
			}
			lines[i] = entry
			replaced = true
		}
	case errors.Is(err, os.ErrNotExist):
	default:
		return false, err
	}
	if !replaced {
		lines = append(lines, entry)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return false, err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*")
	if err != nil {
		return false, err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if err := tmp.Chmod(0600); err != nil {
		tmp.Close()
		return false, err
	}
	if _, err := tmp.WriteString(strings.Join(lines, "\n") + "\n"); err != nil {
		tmp.Close()
		return false, err
	}
	if err := tmp.Close(); err != nil {
		return false, err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return false, err
	}
	return replaced, nil
}

// runHTTPServe is the detached child. It binds the socket, writes the ready
// file (parent then records the pid/port), and serves until SIGTERM/SIGINT.
func runHTTPServe(cmd *cobra.Command, _ []string) error {
	port, _ := cmd.Flags().GetInt("port")
	listen, _ := cmd.Flags().GetString("listen")
	dir, _ := cmd.Flags().GetString("dir")
	certFile, _ := cmd.Flags().GetString("tls-cert")
	keyFile, _ := cmd.Flags().GetString("tls-key")
	allowDelete, _ := cmd.Flags().GetBool("allow-delete")
	allowUpload, _ := cmd.Flags().GetBool("allow-upload")
	allowDir, _ := cmd.Flags().GetBool("allow-dir")
	maxUploadStr, _ := cmd.Flags().GetString("max-upload")
	maxUpload, err := parseRAM(maxUploadStr)
	if err != nil {
		return fmt.Errorf("--max-upload: %w", err)
	}
	adminIPStr, _ := cmd.Flags().GetString("admin-ip")
	adminIPs, err := parseAdminIPs(adminIPStr)
	if err != nil {
		return fmt.Errorf("--admin-ip: %w", err)
	}
	authHashEntries, _ := cmd.Flags().GetStringArray("auth-hash")
	authUsers, err := parseAuthHashes(authHashEntries)
	if err != nil {
		return err
	}
	readyFile, _ := cmd.Flags().GetString("ready-file")
	if (certFile == "") != (keyFile == "") {
		return fmt.Errorf("--tls-cert and --tls-key must be set together")
	}

	ln, err := net.Listen("tcp", net.JoinHostPort(listen, strconv.Itoa(port)))
	if err != nil {
		return fmt.Errorf("listening on %s:%d: %w", listen, port, err)
	}
	actual := ln.Addr().(*net.TCPAddr)

	if readyFile != "" {
		data, _ := json.Marshal(httpReady{Listen: listen, Port: actual.Port})
		tmp := readyFile + ".tmp"
		if err := os.WriteFile(tmp, data, 0644); err != nil {
			ln.Close()
			return fmt.Errorf("writing ready file: %w", err)
		}
		if err := os.Rename(tmp, readyFile); err != nil {
			ln.Close()
			return fmt.Errorf("writing ready file: %w", err)
		}
	}

	srv := &http.Server{
		Handler: httpd.HandlerWithOptions(dir, httpd.Options{
			AllowDelete:    allowDelete,
			AllowUpload:    allowUpload,
			AllowDir:       allowDir,
			MaxUploadBytes: maxUpload,
			AdminIPs:       adminIPs,
			AuthUsers:      authUsers,
		}),
		ReadHeaderTimeout: 10 * time.Second,
	}
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		<-sigCh
		ctx, cancel := context.WithTimeout(context.Background(), httpStopGrace)
		defer cancel()
		_ = srv.Shutdown(ctx)
	}()

	if certFile != "" {
		err = srv.ServeTLS(ln, certFile, keyFile)
	} else {
		err = srv.Serve(ln)
	}
	if readyFile != "" {
		os.Remove(readyFile)
	}
	if err == nil || errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

// httpCertHosts picks the SANs for a generated certificate: every local
// address when listening on a wildcard, otherwise the loopback names plus the
// specific listen address.
func httpCertHosts(listen string) []string {
	switch listen {
	case "", "0.0.0.0", "::", "[::]":
		return tlsca.LocalHosts()
	default:
		return tlsca.LocalHosts(listen)
	}
}

// ensureHTTPCert reuses dir's pair while it is valid for more than 30 days and
// covers every host, regenerating otherwise (pg cert itself is one-shot; a
// long-lived server needs the reuse check).
func ensureHTTPCert(dir string, hosts []string) (string, string, time.Time, error) {
	certPath := filepath.Join(dir, "cert.pem")
	keyPath := filepath.Join(dir, "key.pem")
	if cert := loadHTTPLeaf(certPath); cert != nil {
		if time.Until(cert.NotAfter) > 30*24*time.Hour && hostsCovered(cert, hosts) {
			return certPath, keyPath, cert.NotAfter, nil
		}
	}
	res, err := certgen.Generate(certgen.Options{Hosts: hosts})
	if err != nil {
		return "", "", time.Time{}, err
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return "", "", time.Time{}, err
	}
	if err := os.WriteFile(certPath, res.CertPEM, 0644); err != nil {
		return "", "", time.Time{}, err
	}
	if err := os.WriteFile(keyPath, res.KeyPEM, 0600); err != nil {
		return "", "", time.Time{}, err
	}
	return certPath, keyPath, res.NotAfter, nil
}

func loadHTTPLeaf(certPath string) *x509.Certificate {
	data, err := os.ReadFile(certPath)
	if err != nil {
		return nil
	}
	blk, _ := pem.Decode(data)
	if blk == nil {
		return nil
	}
	cert, err := x509.ParseCertificate(blk.Bytes)
	if err != nil {
		return nil
	}
	return cert
}

func hostsCovered(cert *x509.Certificate, hosts []string) bool {
	for _, h := range hosts {
		if err := cert.VerifyHostname(h); err != nil {
			return false
		}
	}
	return true
}

func validateHTTPCertPair(certPath, keyPath string) (time.Time, error) {
	pair, err := tls.LoadX509KeyPair(certPath, keyPath)
	if err != nil {
		return time.Time{}, fmt.Errorf("cert/key pair unusable: %w", err)
	}
	leaf, err := x509.ParseCertificate(pair.Certificate[0])
	if err != nil {
		return time.Time{}, fmt.Errorf("parsing certificate: %w", err)
	}
	now := time.Now()
	if now.After(leaf.NotAfter) {
		return time.Time{}, fmt.Errorf("certificate expired %s", leaf.NotAfter.Format(time.RFC3339))
	}
	if now.Before(leaf.NotBefore) {
		return time.Time{}, fmt.Errorf("certificate not yet valid (starts %s)", leaf.NotBefore.Format(time.RFC3339))
	}
	return leaf.NotAfter, nil
}
