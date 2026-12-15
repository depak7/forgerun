// Package doctor checks whether a machine is set up to run forgerun: as a
// worker (it runs the microVMs), as serve (everything on one machine) or as
// server (the orchestrator alone). It checks setup only; agents' own quirks
// are handled by their adapters.
//
// Every check reads the machine through Env, so tests can fake any setup.
package doctor

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"strings"
	"time"
)

// Role is what the machine is for.
type Role string

const (
	RoleWorker Role = "worker" // runs the microVMs for an orchestrator elsewhere
	RoleServe  Role = "serve"  // everything on one machine
	RoleServer Role = "server" // the orchestrator alone: no VMs
)

// Status is how a check came out.
type Status string

const (
	Pass Status = "PASS"
	Warn Status = "WARN" // works, but worth fixing
	Fail Status = "FAIL" // forgerun won't work until it's fixed
)

// Result is one check's outcome. Fix is how to put it right; "" if nothing to do.
type Result struct {
	Name   string `json:"name"`
	Status Status `json:"status"`
	Detail string `json:"detail"`
	Fix    string `json:"fix,omitempty"`
}

// What Env.Hello returns when the orchestrator refuses the worker token, or
// is too old to check it.
var (
	ErrTokenRejected = errors.New("worker token rejected")
	ErrOutdated      = errors.New("the orchestrator is older than this worker")
)

// Agent is an agent's credential, for the keys check.
type Agent struct {
	ID         string
	Credential string // credential setting or sign-in method; "" if none
}

// Tailscale reports whether this machine can share Forgerun privately with its
// tailnet. Doctor leaves any existing Serve route untouched.
type Tailscale struct {
	Installed       bool
	Connected       bool
	DNSName         string
	ServeConfigured bool
	ForgerunServed  bool
}

// Env is everything the checks look at. A nil func skips what needs it.
type Env struct {
	GOOS, GOARCH string
	Getenv       func(string) string
	ReadFile     func(string) ([]byte, error)
	Stat         func(string) (fs.FileInfo, error)
	OpenRW       func(string) error // opens a file read-write and closes it
	LookPath     func(string) (string, error)
	Sysctl       func(string) (string, error) // macOS: sysctl -n <name>
	FreeDisk     func(string) (uint64, error) // bytes free for this user under a path
	Memory       func() (uint64, error)       // total bytes of RAM
	Home         string                       // the user's home directory

	Reach   func(ctx context.Context, url string) error // any HTTP answer = reachable
	Runtime func() (string, error)                      // where the microsandbox runtime is
	MSBHome func() (string, error)                      // microsandbox's data directory
	BootVM  func(ctx context.Context) error             // boots a small sandbox, runs a command, removes it
	// Sandbox is the backend sessions use here: "microsandbox" (microVMs)
	// or "gvisor" ("" = microsandbox). GVisor checks Docker and its runsc
	// runtime, for the gvisor backend.
	Sandbox string
	GVisor  func(ctx context.Context) error

	Hello      func(ctx context.Context, server, token string) error // the worker token check; ErrTokenRejected if refused
	Migrations func(ctx context.Context, dbURL string) (applied, total int, err error)
	Docker     func(ctx context.Context) error // `docker info`: nil = running, ErrDockerNotInstalled = no docker command
	GitHub     func(ctx context.Context, token string) (login string, expires time.Time, err error)
	SignIn     func() error // validates the sign-in settings, as serve does at start
	Agents     []Agent
	Tailscale  Tailscale
	Now        func() time.Time
}

const gb = 1 << 30

// Run runs the role's checks, in the order they're worth reading. Booting a
// VM comes last and is skipped when virtualization already failed.
func Run(ctx context.Context, role Role, e Env) []Result {
	var out []Result
	add := func(r Result) { out = append(out, r) }
	vms := role == RoleWorker || role == RoleServe
	gvisor := e.Sandbox == "gvisor"
	if vms {
		add(platform(e))
		if gvisor {
			add(withoutKVM(virtualization(e)))
			add(gvisorReady(ctx, e))
		} else {
			add(virtualization(e))
			add(runtime(e))
			add(msbDatabase(e))
		}
		add(disk(e))
		add(memory(e))
	}
	add(tools(e))
	if vms {
		add(dockerHub(ctx, e))
	}
	if role == RoleWorker {
		add(orchestrator(ctx, e))
	}
	if role == RoleServe && localDatabase(e) {
		add(docker(ctx, e))
	}
	if role == RoleServe || role == RoleServer {
		add(database(ctx, e))
		add(githubToken(ctx, e))
		add(signIn(e))
	}
	if role == RoleServe {
		add(tailscaleAccess(e))
	}
	if role == RoleServer {
		add(workerToken(e))
	}
	if vms {
		add(keys(e))
		if failed(out, "virtualization") || failed(out, "platform") || failed(out, "gVisor") {
			add(Result{Name: "cold start", Status: Warn, Detail: "skipped: this machine can't run microVMs yet"})
		} else {
			add(coldStart(ctx, e))
		}
	}
	return out
}

func tailscaleAccess(e Env) Result {
	r := Result{Name: "Tailscale access"}
	switch {
	case !e.Tailscale.Installed:
		r.Status = Warn
		r.Detail = "Tailscale is not installed; local access still works"
		r.Fix = "install Tailscale from https://tailscale.com/download, sign in, then run forgerun doctor"
	case !e.Tailscale.Connected:
		r.Status = Warn
		r.Detail = "Tailscale is installed but this laptop is not connected"
		r.Fix = "connect this laptop to your tailnet, then run forgerun doctor"
	case e.Tailscale.ForgerunServed:
		r.Status = Pass
		host := strings.TrimSuffix(e.Tailscale.DNSName, ".")
		if host == "" {
			r.Detail = "Forgerun is shared with your tailnet through Tailscale Serve"
		} else {
			r.Detail = "https://" + host
		}
	case e.Tailscale.ServeConfigured:
		r.Status = Warn
		r.Detail = "Tailscale Serve already has another route; it was left unchanged"
		r.Fix = "review `tailscale serve status` before changing its existing route"
	default:
		r.Status = Warn
		r.Detail = "connected to Tailscale; Forgerun is not shared yet"
		r.Fix = "run forgerun doctor in a terminal and choose to set up private access"
	}
	return r
}

// Failed reports whether any check failed.
func Failed(rs []Result) bool {
	for _, r := range rs {
		if r.Status == Fail {
			return true
		}
	}
	return false
}

func failed(rs []Result, name string) bool {
	for _, r := range rs {
		if r.Name == name && r.Status == Fail {
			return true
		}
	}
	return false
}

func platform(e Env) Result {
	r := Result{Name: "platform", Detail: e.GOOS + "/" + e.GOARCH}
	switch {
	case e.GOOS == "darwin" && e.GOARCH == "arm64":
		r.Status, r.Detail = Pass, "macOS on Apple Silicon"
	case e.GOOS == "darwin":
		r.Status, r.Detail = Fail, "an Intel Mac: microVMs need Apple Silicon"
		r.Fix = "run VMs on an Apple Silicon Mac or a Linux machine with KVM (this Mac can still be the orchestrator: forgerun server)"
	case e.GOOS == "linux" && (e.GOARCH == "amd64" || e.GOARCH == "arm64"):
		r.Status = Pass
	default:
		r.Status, r.Fix = Fail, "microVMs run on macOS (Apple Silicon) or Linux (x86_64, arm64)"
	}
	return r
}

func virtualization(e Env) Result {
	r := Result{Name: "virtualization"}
	if e.GOOS == "darwin" {
		v, err := call1(e.Sysctl, "kern.hv_support")
		if err == nil && strings.TrimSpace(v) == "1" {
			r.Status, r.Detail = Pass, "Hypervisor.framework available"
			return r
		}
		r.Status, r.Detail = Fail, "Hypervisor.framework isn't available"
		r.Fix = "needs macOS 11 or later on Apple Silicon, not inside a VM"
		return r
	}
	if _, err := e.Stat("/dev/kvm"); err == nil {
		if err := e.OpenRW("/dev/kvm"); err != nil {
			r.Status, r.Detail = Fail, "/dev/kvm exists, but your user can't use it"
			r.Fix = "sudo usermod -aG kvm $USER, then log out and back in"
			return r
		}
		r.Status, r.Detail = Pass, "/dev/kvm usable"
		return r
	}
	flags := cpuFlags(e)
	vmx := flags["vmx"] || flags["svm"]
	inVM := flags["hypervisor"]
	r.Status = Fail
	switch {
	case vmx && inVM:
		r.Detail = "this machine is a VM: the CPU offers virtualization, but there's no /dev/kvm"
		r.Fix = "try: sudo modprobe kvm_intel (or kvm_amd). If that fails, the provider's kernel has no KVM: use a VM with nested virtualization or a bare-metal machine"
	case vmx:
		r.Detail = "the CPU supports virtualization, but /dev/kvm is missing"
		r.Fix = "sudo modprobe kvm_intel (Intel) or sudo modprobe kvm_amd (AMD)"
	case inVM:
		r.Detail = "this machine is a VM without nested virtualization"
		r.Fix = "turn on nested virtualization at your provider, or use a bare-metal machine"
	case e.GOARCH == "arm64":
		r.Detail = "/dev/kvm is missing"
		r.Fix = "use a kernel with KVM enabled, on hardware that supports it"
	default:
		r.Detail = "CPU virtualization is off or unsupported"
		r.Fix = "turn on Intel VT-x or AMD-V (SVM) in the BIOS/UEFI settings"
	}
	return r
}

// cpuFlags are the flags in /proc/cpuinfo.
func cpuFlags(e Env) map[string]bool {
	flags := map[string]bool{}
	b, err := call1(e.ReadFile, "/proc/cpuinfo")
	if err != nil {
		return flags
	}
	for line := range strings.SplitSeq(string(b), "\n") {
		name, val, ok := strings.Cut(line, ":")
		if !ok || strings.TrimSpace(name) != "flags" {
			continue
		}
		for f := range strings.FieldsSeq(val) {
			flags[f] = true
		}
		break // every core lists the same flags
	}
	return flags
}

// withoutKVM turns a missing KVM into a note: with the gvisor backend,
// sessions don't need it.
func withoutKVM(r Result) Result {
	if r.Status == Fail {
		r.Status = Warn
		r.Detail = "no microVMs here (" + r.Detail + "): sessions use gVisor instead"
		r.Fix = "optional: " + r.Fix + ", for microVMs"
	}
	return r
}

// gvisorReady checks Docker and its runsc runtime.
func gvisorReady(ctx context.Context, e Env) Result {
	r := Result{Name: "gVisor"}
	if e.GVisor == nil {
		return skipped(r)
	}
	if err := e.GVisor(ctx); err != nil {
		r.Status, r.Detail = Fail, err.Error()
		r.Fix = "install Docker and gVisor (the installer does both), then: sudo runsc install --runtime=forgerun-runsc -- --overlay2=none && sudo systemctl restart docker; your user needs to be in the docker group"
		return r
	}
	r.Status, r.Detail = Pass, "Docker with the forgerun-runsc runtime"
	return r
}

func runtime(e Env) Result {
	r := Result{Name: "microsandbox runtime"}
	if e.Runtime == nil {
		return skipped(r)
	}
	if path, err := e.Runtime(); err == nil {
		r.Status, r.Detail = Pass, path
		return r
	}
	r.Status, r.Detail = Pass, "not installed yet: forgerun installs it on its first start"
	return r
}

// sqliteHeader starts every SQLite database file.
var sqliteHeader = []byte("SQLite format 3\x00")

func msbDatabase(e Env) Result {
	r := Result{Name: "microsandbox database"}
	if e.MSBHome == nil {
		return skipped(r)
	}
	home, err := e.MSBHome()
	if err != nil {
		r.Status, r.Detail = Warn, err.Error()
		return r
	}
	path := home + "/db/msb.db"
	b, err := e.ReadFile(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		r.Status, r.Detail = Pass, "none yet: created on first start"
	case err != nil:
		r.Status, r.Detail = Fail, "can't read "+path+": "+err.Error()
	case !bytes.HasPrefix(b, sqliteHeader):
		r.Status, r.Detail = Fail, path+" is damaged (not an SQLite database)"
		r.Fix = "move it aside: mv " + path + " ~/msb.db.broken (microsandbox makes a new one; saved snapshots are forgotten)"
	default:
		r.Status, r.Detail = Pass, path
	}
	return r
}

func disk(e Env) Result {
	r := Result{Name: "disk"}
	if e.FreeDisk == nil {
		return skipped(r)
	}
	free, err := e.FreeDisk(e.Home)
	if err != nil {
		r.Status, r.Detail = Warn, err.Error()
		return r
	}
	r.Detail = fmt.Sprintf("%.0f GB free in %s", float64(free)/gb, e.Home)
	switch {
	case free < 5*gb:
		r.Status, r.Fix = Fail, "agent images and warm-start snapshots need at least 5 GB; 20 GB or more is comfortable"
	case free < 20*gb:
		r.Status, r.Fix = Warn, "fine to start; snapshots default to a 20 GB budget (lower it with -snapshot-budget)"
	default:
		r.Status = Pass
	}
	return r
}

func memory(e Env) Result {
	r := Result{Name: "memory"}
	if e.Memory == nil {
		return skipped(r)
	}
	total, err := e.Memory()
	if err != nil {
		r.Status, r.Detail = Warn, err.Error()
		return r
	}
	// Each open session's VM gets 2 GB; leave about 2 GB for the host.
	sessions := (int64(total) - 2*gb) / (2 * gb)
	r.Detail = fmt.Sprintf("%.0f GB: room for about %d session(s) at 2 GB each", float64(total)/gb, max(sessions, 0))
	switch {
	case sessions < 1:
		r.Status, r.Fix = Fail, "a session's VM needs 2 GB on top of what the machine itself uses: 4 GB of RAM at least"
	case sessions < 4:
		r.Status, r.Fix = Warn, fmt.Sprintf("start it with -sessions %d so it never opens more than fit", sessions)
	default:
		r.Status = Pass
	}
	return r
}

func tools(e Env) Result {
	r := Result{Name: "git and tar"}
	var missing []string
	for _, t := range []string{"git", "tar"} {
		if _, err := e.LookPath(t); err != nil {
			missing = append(missing, t)
		}
	}
	if len(missing) > 0 {
		r.Status, r.Detail = Fail, strings.Join(missing, " and ")+" not found"
		r.Fix = "install " + strings.Join(missing, " and ") + " (forgerun uses them to fetch repos and push branches)"
		return r
	}
	r.Status, r.Detail = Pass, "found"
	return r
}

func dockerHub(ctx context.Context, e Env) Result {
	r := Result{Name: "image registry"}
	if e.Reach == nil {
		return skipped(r)
	}
	if err := e.Reach(ctx, "https://registry-1.docker.io/v2/"); err != nil {
		r.Status, r.Detail = Fail, "can't reach Docker Hub: "+err.Error()
		r.Fix = "agent images come from Docker Hub: check DNS and that registry-1.docker.io:443 isn't blocked"
		return r
	}
	r.Status, r.Detail = Pass, "Docker Hub reachable (agent images)"
	return r
}

func orchestrator(ctx context.Context, e Env) Result {
	r := Result{Name: "orchestrator", Status: Fail}
	server, token := e.Getenv("FORGERUN_SERVER"), e.Getenv("FORGERUN_WORKER_TOKEN")
	switch {
	case server == "":
		r.Detail, r.Fix = "FORGERUN_SERVER isn't set", "set it to the orchestrator's address, e.g. https://forgerun.example.com"
		return r
	case token == "":
		r.Detail, r.Fix = "FORGERUN_WORKER_TOKEN isn't set", "use the orchestrator's FORGERUN_WORKER_TOKEN"
		return r
	case e.Hello == nil:
		return skipped(r)
	}
	err := e.Hello(ctx, server, token)
	switch {
	case err == nil:
		r.Status, r.Detail = Pass, server+": reachable, worker token accepted"
		if u, perr := url.Parse(server); perr == nil && u.Scheme == "http" && !loopback(u.Hostname()) {
			r.Status, r.Fix = Warn, "use https: over http the worker token and repo tokens travel unencrypted"
		}
	case errors.Is(err, ErrOutdated):
		r.Detail, r.Fix = server+": the orchestrator is older than this worker", "update forgerun on the orchestrator and redeploy it"
	case errors.Is(err, ErrTokenRejected):
		r.Detail, r.Fix = server+": the worker token was rejected", "copy the orchestrator's FORGERUN_WORKER_TOKEN exactly"
	default:
		r.Detail, r.Fix = err.Error(), "check FORGERUN_SERVER, and that the orchestrator is running"
	}
	return r
}

// ErrDockerNotInstalled is what Env.Docker returns when there's no docker
// command; any other error means Docker is installed but not answering.
var ErrDockerNotInstalled = errors.New("docker isn't installed")

// docker checks that Docker can run the dev database. Serve keeps its data
// in Postgres and the dev setup runs it with docker compose, so a dead
// Docker is usually why the database check can only say "can't connect".
// A localhost URL doesn't prove Docker runs the database (it may be a
// native Postgres), so this only ever warns: the database check owns the
// blocking verdict.
func docker(ctx context.Context, e Env) Result {
	r := Result{Name: "docker"}
	if e.Docker == nil {
		return skipped(r)
	}
	err := e.Docker(ctx)
	switch {
	case err == nil:
		r.Status, r.Detail = Pass, "installed and running"
	case errors.Is(err, ErrDockerNotInstalled):
		r.Status, r.Detail = Warn, "not installed"
		r.Fix = "install Docker (Docker Desktop on a Mac, docker.io or docker-ce on Linux): the dev database runs with docker compose up -d"
	default:
		msg, _, _ := strings.Cut(err.Error(), "\n")
		r.Status, r.Detail = Warn, "installed, but not running: "+msg
		if e.GOOS == "darwin" {
			r.Fix = "start Docker Desktop"
		} else {
			r.Fix = "start Docker (sudo systemctl start docker), then the database: docker compose up -d"
		}
	}
	return r
}

// localDatabase reports whether serve's database is on this machine: no URL
// means the default, the docker compose database on localhost.
func localDatabase(e Env) bool {
	raw := cmp.Or(e.Getenv("FORGERUN_DATABASE_URL"), e.Getenv("DATABASE_URL"))
	if raw == "" {
		return true
	}
	if u, err := url.Parse(raw); err == nil && u.Host != "" {
		return loopback(u.Hostname())
	}
	// A key=value DSN instead of a URL.
	for field := range strings.FieldsSeq(raw) {
		if k, v, ok := strings.Cut(field, "="); ok && k == "host" {
			return loopback(v)
		}
	}
	return false
}

func database(ctx context.Context, e Env) Result {
	r := Result{Name: "database", Status: Fail}
	if e.Migrations == nil {
		return skipped(r)
	}
	dbURL := cmp.Or(e.Getenv("FORGERUN_DATABASE_URL"), e.Getenv("DATABASE_URL"))
	applied, total, err := e.Migrations(ctx, dbURL)
	if err != nil {
		msg, _, _ := strings.Cut(err.Error(), "\n") // pgx lists every address it tried
		r.Detail = "can't connect: " + strings.TrimSuffix(msg, ":")
		r.Fix = "start Postgres (docker compose up -d), or set FORGERUN_DATABASE_URL"
		return r
	}
	switch {
	case applied > total:
		r.Status, r.Detail = Warn, fmt.Sprintf("the database has %d migrations, this forgerun knows %d", applied, total)
		r.Fix = "a newer forgerun used this database: update this one"
	case applied < total:
		r.Status, r.Detail = Pass, fmt.Sprintf("connected; %d of %d migrations applied (the rest run on start)", applied, total)
	default:
		r.Status, r.Detail = Pass, fmt.Sprintf("connected; all %d migrations applied", total)
	}
	return r
}

func githubToken(ctx context.Context, e Env) Result {
	r := Result{Name: "GITHUB_TOKEN", Status: Fail}
	tok := e.Getenv("GITHUB_TOKEN")
	if tok == "" {
		r.Detail, r.Fix = "not set", "forgerun pushes branches with it: a fine-grained token with Contents and Pull requests read/write"
		return r
	}
	if e.GitHub == nil {
		return skipped(r)
	}
	login, expires, err := e.GitHub(ctx, tok)
	if err != nil {
		r.Detail, r.Fix = "GitHub refused it: "+err.Error(), "make a new token (it may have expired or been revoked)"
		return r
	}
	r.Status, r.Detail = Pass, "valid, as "+login
	if !expires.IsZero() {
		left := expires.Sub(e.Now())
		r.Detail += ", expires " + expires.Format(time.DateOnly)
		if left < 14*24*time.Hour {
			r.Status, r.Fix = Warn, fmt.Sprintf("expires in %d days: make a new one before then", int(left.Hours()/24))
		}
	}
	return r
}

func signIn(e Env) Result {
	r := Result{Name: "sign-in"}
	if e.SignIn != nil {
		if err := e.SignIn(); err != nil {
			r.Status, r.Detail = Fail, err.Error()
			return r
		}
	}
	if user := e.Getenv("FORGERUN_USERNAME"); user != "" {
		r.Status, r.Detail = Pass, "on, as "+user
		return r
	}
	r.Status, r.Detail = Pass, "off: local mode, for this machine only"
	return r
}

func workerToken(e Env) Result {
	r := Result{Name: "worker token"}
	if len(e.Getenv("FORGERUN_WORKER_TOKEN")) < 16 {
		r.Status, r.Detail = Fail, "FORGERUN_WORKER_TOKEN is missing or shorter than 16 characters"
		r.Fix = "set it to a random value (openssl rand -hex 32); workers connect with the same one"
		return r
	}
	r.Status, r.Detail = Pass, "set"
	return r
}

func keys(e Env) Result {
	r := Result{Name: "agent credentials"}
	var set, missing []string
	needsCodexLogin, needsOtherCredentials := false, false
	for _, a := range e.Agents {
		if a.Credential == "" {
			continue
		}
		if e.Getenv(a.Credential) != "" {
			set = append(set, a.ID)
		} else {
			missing = append(missing, a.ID+" ("+a.Credential+")")
			if a.ID == "codex" {
				needsCodexLogin = true
			} else {
				needsOtherCredentials = true
			}
		}
	}
	fix := "only models that need no key (OpenCode's free ones) will run; add keys to the env file for the others"
	if needsCodexLogin {
		fix = "run `forgerun codex login` to sign in with ChatGPT, or set CODEX_API_KEY for API billing"
		if needsOtherCredentials {
			fix += "; add other missing agent credentials to the env file"
		}
	}
	switch {
	case len(set) == 0:
		r.Status, r.Detail = Warn, "none set"
		r.Fix = fix
	default:
		r.Status, r.Detail = Pass, "set: "+strings.Join(set, ", ")
		if len(missing) > 0 {
			r.Detail += "; not set: " + strings.Join(missing, ", ")
			if needsCodexLogin {
				r.Fix = "run `forgerun codex login` for Codex ChatGPT sign-in, or set CODEX_API_KEY for API billing"
				if needsOtherCredentials {
					r.Fix += "; configure the other missing agent credentials"
				}
			}
		}
	}
	return r
}

func coldStart(ctx context.Context, e Env) Result {
	r := Result{Name: "cold start"}
	if e.BootVM == nil {
		r.Status, r.Detail = Pass, "skipped (-quick)"
		return r
	}
	start := e.Now()
	if err := e.BootVM(ctx); err != nil {
		r.Status, r.Detail = Fail, "couldn't start a sandbox: "+err.Error()
		r.Fix = "see the virtualization and microsandbox checks above"
		if strings.Contains(err.Error(), "socket path is too long") {
			r.Fix = "the home folder's path is too long for the VM's sockets: set MSB_HOME to a short folder, e.g. MSB_HOME=/opt/msb"
		}
		return r
	}
	took := e.Now().Sub(start)
	what := "a microVM"
	if e.Sandbox == "gvisor" {
		what = "a gVisor sandbox"
	}
	r.Status, r.Detail = Pass, fmt.Sprintf("started %s and ran a command in %.1fs", what, took.Seconds())
	if took > time.Minute {
		r.Detail += " (the first run also downloads the runtime and a small image)"
	}
	return r
}

func skipped(r Result) Result {
	r.Status, r.Detail = Warn, "not checked"
	return r
}

func call1[T any](f func(string) (T, error), arg string) (T, error) {
	if f == nil {
		var zero T
		return zero, errors.New("unavailable")
	}
	return f(arg)
}

func loopback(host string) bool {
	return host == "localhost" || host == "127.0.0.1" || host == "::1"
}
