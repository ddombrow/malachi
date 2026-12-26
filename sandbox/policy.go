// Package sandbox confines what model-chosen commands and file tools may
// touch: writes only under a set of writable roots, reads inside private home
// containers only under a set of readable roots, no access at all to hidden paths
// (credentials, malachi's own home), and optionally no network.
//
// Commands are confined by the operating system (Seatbelt on macOS, Landlock
// and seccomp on Linux); the file tools, which run inside malachi, check the
// same Policy themselves. It is a fence against a prompt-injected command, not
// a virtual machine: anything readable and not hidden can still be read, and
// with the network on it can be sent somewhere.
//
// The package depends on nothing else in this module.
package sandbox

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
)

// Policy is what one sandboxed command or file tool may do. Paths are
// absolute and canonical (symlinks resolved, as far as they exist).
type Policy struct {
	Enabled bool
	Network bool // outbound IP networking
	// Loopback gives commands, with the network off, IP networking on a
	// loopback interface: they can serve and connect to themselves (a test
	// suite's servers, a dev server a job runs) but reach nothing beyond.
	// On Linux the loopback is private, in a network namespace that a
	// session's commands share (see LoopbackSession), so it reaches neither
	// the network nor the host's own localhost services; where no namespace
	// can be made the setting has no effect and the network stays off. On
	// macOS the loopback is the host's: commands may connect to localhost,
	// every local service included, and listen on any interface (Seatbelt
	// cannot confine binding to loopback), so it is in force only when
	// LoopbackAsked.
	Loopback bool
	// LoopbackAsked says the user asked for Loopback, where it is otherwise
	// on by default. Asked for and not to be had, Weakness says so, as it
	// says what the shared loopback opens on macOS, where only asking has
	// it; had by default or not at all, there is nothing to say.
	LoopbackAsked bool
	// UnixSockets allows connecting to any Unix socket. Off, commands cannot
	// reach local daemons such as Docker or ssh-agent, which would let them
	// act outside the sandbox (a container mounting the home directory, a
	// push with loaded keys). On macOS sockets under writable roots still
	// work. On Linux, sockets the command made itself work (on a kernel whose
	// Landlock can tell them apart, ABI 9; on older ones none can be made).
	UnixSockets bool
	// GPU lets commands use the graphics processor, for rendering and
	// compute off screen. It opens the GPU's drivers, a large kernel
	// surface, and nothing else: no window, no display. See gpuDrivers
	// (macOS) and gpuDevicePatterns (Linux).
	GPU bool
	// PTY lets commands create pseudo-terminals (script, tmux, expect, a
	// debugger's inferior). macOS cannot tell a terminal a command made
	// from the user's other terminal windows, so this also lets commands
	// read what is typed in those and write to them. Off, no terminal
	// device opens. On Linux commands get a set of pseudo-terminals of
	// their own, which holds no one else's, by running in a user namespace
	// (see privatePTYAttr for what that changes).
	PTY bool
	// Services are system services commands may reach beyond the built-in
	// list, by exact name, for a tool that needs one. A service acts
	// outside the sandbox, so each is the user's decision. macOS only.
	Services []string
	// VM runs shell commands in a Linux virtual machine of the session's
	// own, made from the image VMImage, that sees only the roots the user
	// granted (see VMSpecFor) and none of the built-in defaults. MCP
	// servers stay under the operating system's sandbox, which the file
	// tools follow too; a session working on a clone runs git in the VM. macOS (Apple silicon) and
	// Linux only.
	VM      bool
	VMImage string
	// VMPaths moves roots in the VM: a root at or under a key is seen in
	// the VM under the value instead of its own path. A session working on a
	// clone of the project mounts the clone where the project is.
	VMPaths map[string]string
	// VMSetup are commands run as root on VMImage to make the image the
	// VM is made from (see VMSpec.Setup). VMVolumes are disks of the VM's
	// own that outlive it (VMVolume). The session sets both, from the
	// user's settings.
	VMSetup   []string
	VMVolumes []VMVolume
	// VMInPlace has the VM work on the project itself, not a clone; the
	// session decides what that takes. VMReadOnly are directories the VM
	// sees read-only even inside a writable root: in place, the
	// repository's git directories, whose hooks and configuration git
	// runs outside the VM.
	VMInPlace  bool
	VMReadOnly []string
	// VMEnv are variables every command in the VM gets, NAME=value, over
	// its own: stand-ins for credentials the VM's proxy adds, so tools
	// that want a token in the environment run. From the user's settings.
	VMEnv    []string
	Writable []string // roots under which writes are allowed
	// Private directories (the user's home) are readable only under a
	// Readable or Writable root. Everything outside them stays readable:
	// commands need the system's files to run at all, and private data
	// lives in the home directory.
	Private  []string
	Readable []string // roots readable inside Private directories
	Hidden   []string // neither readable nor writable; wins over everything
}

// Config is everything a Policy is built from: settings, per-project grants
// and command-line flags all end up here, so there is one place that decides.
type Config struct {
	Disabled bool
	Cwd      string // the project; writable
	Home     string // malachi's home (sessions, .env, settings); hidden
	NoNet    bool
	// Loopback gives commands loopback networking, and LoopbackAsked says
	// the user asked for it; see Policy.
	Loopback      bool
	LoopbackAsked bool
	// UnixSockets allows connecting to any Unix socket; see Policy.
	UnixSockets bool
	// GPU lets commands use the graphics processor; see Policy.
	GPU bool
	// PTY lets commands create pseudo-terminals; see Policy.
	PTY bool
	// Services are extra system services commands may reach; see Policy.
	Services []string
	// VM runs shell commands in a virtual machine made from VMImage (the
	// default image when empty); see Policy.
	VM      bool
	VMImage string
	// VMInPlace has the VM work on the project itself; see Policy.
	VMInPlace bool
	// ReadAnywhere lifts the read confinement: the user's home becomes
	// readable outside the readable roots too, hidden paths aside.
	ReadAnywhere bool
	// Writable, Readable and Hidden extend the defaults. Unhidden removes
	// default hidden paths, never malachi's home or an entry of Hidden: a
	// default equal to or under one of these is dropped.
	Writable []string
	Readable []string
	Hidden   []string
	Unhidden []string
}

// privateHomeContainers returns existing multi-user home containers. They are
// private even when the runtime's current home is elsewhere (for example a
// host /Users mounted into a Linux VM whose HOME is /home/lima.guest).
func privateHomeContainers(userHome, cwd string) []string {
	return privateHomeContainersWith(userHome, cwd, newCanonicalizer())
}

func privateHomeContainersWith(userHome, cwd string, cc *canonicalizer) []string {
	var out []string
	canonHome := cc.canonical(userHome)
	canonCwd := cc.canonical(cwd)
	for _, root := range []string{"/Users", "/home"} {
		// Canonical, as the paths compared with it are: /home is a link on
		// some systems (to /var/home, for one), and the container would
		// otherwise never be found to hold the home directory inside it.
		root = cc.canonical(root)
		if info, err := os.Stat(root); err == nil && info.IsDir() &&
			(within(canonHome, root) || within(canonCwd, root)) {
			out = append(out, root)
		}
	}
	return out
}

// canonicalizer memoizes Canonical lookups within a single Build call. Most
// default roots share common ancestors (userHome, ~/Library/Caches, /var/...)
// and do not exist on disk; resolving each parent once and short-circuiting
// descendants of missing directories avoids redundant Lstat syscalls without
// keeping any global cache across calls.
type canonicalizer struct {
	cache   map[string]string
	missing map[string]bool
}

func newCanonicalizer() *canonicalizer {
	return &canonicalizer{
		cache:   make(map[string]string, 128),
		missing: make(map[string]bool, 64),
	}
}

func (cc *canonicalizer) canonical(p string) string {
	if p == "" {
		return ""
	}
	p = filepath.Clean(p)
	if r, ok := cc.cache[p]; ok {
		return r
	}
	parent := filepath.Dir(p)
	if parent == p {
		cc.cache[p] = p
		return p
	}
	cp := cc.canonical(parent)
	joined := filepath.Join(cp, filepath.Base(p))
	if cc.missing[parent] {
		cc.missing[p] = true
		cc.cache[p] = joined
		return joined
	}
	info, err := os.Lstat(joined)
	if err != nil {
		// Path does not exist: canonical parent + leaf is exact.
		cc.missing[p] = true
		cc.cache[p] = joined
		return joined
	}
	if info.Mode()&os.ModeSymlink == 0 {
		// Existing non-symlink under an already-canonical parent.
		cc.cache[p] = joined
		return joined
	}
	// Symlink: resolve fully via EvalSymlinks (falling back to joined).
	if r, err := filepath.EvalSymlinks(joined); err == nil {
		cc.cache[p] = r
		return r
	}
	cc.cache[p] = joined
	return joined
}

func (cc *canonicalizer) all(paths []string) []string {
	out := make([]string, 0, len(paths))
	for _, p := range paths {
		if p == "" || !filepath.IsAbs(p) {
			continue
		}
		out = append(out, cc.canonical(p))
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// Build turns c into a Policy with the default writable roots and hidden
// paths for this user and platform.
func Build(c Config) Policy {
	cc := newCanonicalizer()
	p := Policy{Enabled: !c.Disabled, Network: !c.NoNet, Loopback: c.Loopback, LoopbackAsked: c.Loopback && c.LoopbackAsked, UnixSockets: c.UnixSockets, GPU: c.GPU, PTY: c.PTY}
	if c.VM && !c.Disabled {
		p.VM, p.VMImage, p.VMInPlace = true, c.VMImage, c.VMInPlace
		if p.VMImage == "" {
			p.VMImage = DefaultVMImage
		}
	}
	userHome, _ := os.UserHomeDir()
	canonHome := cc.canonical(userHome)
	inHome := func(rel string) string {
		if userHome == "" {
			return ""
		}
		return filepath.Join(userHome, rel)
	}
	safeDerived := func(path string) string {
		if path == "" || !filepath.IsAbs(path) {
			return ""
		}
		root := cc.canonical(path)
		volumeRoot := filepath.Clean(filepath.VolumeName(root) + string(filepath.Separator))
		if root == volumeRoot || canonHome != "" && within(canonHome, root) {
			return ""
		}
		return root
	}

	// /tmp is checked like the derived roots: with HOME under it, as in some
	// containers, it would make the whole home directory writable.
	writable := []string{c.Cwd, safeDerived("/tmp"), safeDerived(os.TempDir())}
	if dir, err := os.UserCacheDir(); err == nil {
		names := toolCaches
		if runtime.GOOS == "darwin" {
			names = slices.Concat(names, darwinCaches)
		}
		for _, name := range names {
			writable = append(writable, safeDerived(filepath.Join(dir, name)))
		}
	}
	if runtime.GOOS == "linux" {
		// POSIX semaphores and shared memory are files here: without it
		// Python's multiprocessing (and so every process pool) cannot make
		// a lock, and headless browsers cannot start.
		writable = append(writable, "/dev/shm")
	}
	writable = append(writable, safeDerived(os.Getenv("GOCACHE")), safeDerived(goModCache(userHome)),
		safeDerived(goSumDB(userHome)),
		// Not ~/.rustup, whose toolchains are the cargo and rustc you run
		// yourself, nor npm's _npx, the packages npx installed and runs
		// again without checking them (MCP servers are often started so):
		// a command that could write either would be choosing what runs
		// outside the sandbox next.
		inHome(".npm/_cacache"), inHome(".npm/_logs"),
		inHome(".cargo/registry"), inHome(".cargo/git"),
		inHome(".cache/clang"),                        // Swift's module cache
		inHome("Library/Developer/Xcode/DerivedData")) // xcodebuild's build directory
	for _, dir := range darwinClangCaches(os.TempDir()) {
		writable = append(writable, safeDerived(dir))
	}
	// Maven's and Gradle's caches and working state, by name: their
	// settings beside them (settings.xml, gradle.properties, init.d) run or
	// configure every later build, and stay read-only. So do the JDKs Gradle
	// installed and the Mavens mvnw did, which are programs. The Gradles
	// gradlew installed are too, but gradlew locks a file beside them each
	// time it runs and fails if it cannot.
	for _, rel := range []string{".m2/repository",
		".gradle/caches", ".gradle/wrapper", ".gradle/daemon", ".gradle/native",
		".gradle/notifications", ".gradle/workers", ".gradle/kotlin", ".gradle/.tmp"} {
		writable = append(writable, inHome(rel))
	}
	writable = append(writable, c.Writable...)

	// Home directories are private containers, not just the current user's
	// home. On macOS the host homes live under /Users; on Linux (including
	// common VM/container layouts) they live under /home. Keeping the
	// containers private prevents a policy that happens to use the VM's home
	// (for example /home/lima.guest) from exposing sibling users or mounted
	// host homes.
	private := privateHomeContainersWith(userHome, c.Cwd, cc)
	var readable []string
	if c.ReadAnywhere {
		// ReadAnywhere applies to this user's home, not to sibling homes.
		if userHome != "" {
			readable = append(readable, userHome)
		}
	} else if userHome != "" {
		private = append(private, userHome)
		readable = append(defaultReadableWith(userHome, canonHome, cc), c.Cwd)
		readable = append(readable, c.Readable...)
	}

	// Unhidden removes defaults only. malachi's home holds the API keys and
	// the settings that decide this policy, and stays hidden whatever is
	// listed; so does a path the user hid themselves.
	defaults := make([]string, 0, len(defaultHidden)+4)
	for _, rel := range defaultHidden {
		defaults = append(defaults, inHome(rel))
	}
	if runtime.GOOS == "linux" {
		defaults = append(defaults, linuxHidden(os.Getenv("XDG_RUNTIME_DIR"), os.Getuid())...)
	}
	unhidden := cc.all(c.Unhidden)
	defaults = slices.DeleteFunc(cc.all(defaults), func(h string) bool {
		return slices.ContainsFunc(unhidden, func(u string) bool { return within(h, u) })
	})
	hidden := slices.Concat(cc.all([]string{c.Home}), defaults, cc.all(c.Hidden))
	if runtime.GOOS == "linux" {
		// The user's other terminals: a command could read what is typed
		// in them. (On macOS the profile closes them; see Policy.PTY.)
		hidden = append(hidden, "/dev/pts")
	}

	for _, s := range c.Services {
		if s = strings.TrimSpace(s); s != "" && !slices.Contains(p.Services, s) {
			p.Services = append(p.Services, s)
		}
	}
	p.Writable, p.Hidden = cc.all(writable), hidden
	p.Private, p.Readable = cc.all(private), cc.all(readable)
	return p
}

// toolCaches are the directories under the user's cache directory
// (~/.cache on Linux, ~/Library/Caches on macOS) that commands may write:
// the caches of compilers, package managers, linters and test tools, by
// name. The cache directory as a whole is not writable, because it is not
// only caches of that kind. On Linux shells load code from it (oh-my-zsh's
// and fish's completions, Powerlevel10k's instant prompt, which .zshrc
// sources), so a file written there runs in the user's next shell, outside
// the sandbox; on macOS apps keep the updates they are about to install
// there (*.ShipIt); and browsers and other programs keep what they fetched
// there. A tool whose cache is not listed needs its directory added as a
// writable root.
//
// Hugging Face's directory is listed by its parts, since the login token is
// kept beside them.
var toolCaches = []string{
	// Go
	"go-build", "golangci-lint", "gopls", "staticcheck", "goimports",
	// Python
	"pip", "pipx", "uv", "pypoetry", "pdm", "hatch", "pre-commit", "ruff", "black", "pylint", "jedi", "matplotlib",
	"huggingface/hub", "huggingface/datasets", "huggingface/xet", "huggingface/modules", "torch",
	// JavaScript
	"yarn", "pnpm", "deno", "node-gyp", "node", "typescript", "turbo", "electron", "electron-builder",
	"ms-playwright", "puppeteer", "Cypress",
	// C, C++, Rust, Zig
	"clang", "ccache", "sccache", "zig", "bazel", "bazelisk", "vcpkg", "conan",
	// JVM, .NET, Ruby, PHP, Dart, Elixir, Haskell, Nix
	"coursier", "JNA", "kotlin", "NuGetPackages", "bundle", "composer", "dart", "mix", "rebar3", "cabal", "nix",
	// Infrastructure tools
	"helm", "terraform", "ansible",
}

// darwinCaches are the caches with names of their own on macOS.
var darwinCaches = []string{
	"com.apple.python", // the system Python's bytecode
	"com.apple.dt.Xcode", "com.apple.dt.xcodebuild", "org.swift.swiftpm", "CocoaPods", "org.carthage.CarthageKit",
	"Mozilla.sccache", "ms-playwright-go",
}

// linuxHidden are what a Linux system keeps outside the home directory that
// a command has no business reading:
//
//   - The user's runtime directory (/run/user/<uid>): the X11 and ICE
//     authority cookies, the desktop's settings database, and where podman
//     and skopeo keep registry credentials (containers/auth.json).
//   - The systemd journal, which holds what every program of the user's has
//     logged.
//
// They are hidden rather than private so that the directories holding them
// (/run, /var/log) can still be listed.
func linuxHidden(runtimeDir string, uid int) []string {
	out := []string{"/run/user/" + strconv.Itoa(uid), "/var/log/journal", "/run/log/journal"}
	if filepath.IsAbs(runtimeDir) {
		out = append(out, runtimeDir)
	}
	return out
}

// darwinClangCaches are where clang and the Swift interpreter keep compiled
// modules on macOS: under the per-user cache directory, which sits beside
// the per-user temporary directory (.../T and .../C), as "clang" for the
// Command Line Tools and "org.llvm.clang" for Xcode, which also caches what
// it learns about SDKs in "com.apple.DeveloperTools". Only those parts are
// returned, since other programs' caches live there too. Elsewhere, or when
// the temporary directory is not the per-user one, there are none.
func darwinClangCaches(tmp string) []string {
	tmp = filepath.Clean(tmp)
	if runtime.GOOS != "darwin" || filepath.Base(tmp) != "T" || !strings.HasPrefix(tmp, "/var/folders/") {
		return nil
	}
	cache := filepath.Join(filepath.Dir(tmp), "C")
	return []string{filepath.Join(cache, "clang"), filepath.Join(cache, "org.llvm.clang"), filepath.Join(cache, "com.apple.DeveloperTools")}
}

// defaultReadable are the places in the user's home that ordinary commands
// read to run: toolchains and package managers, binaries on PATH, git's
// configuration and the malachi binary itself (on Linux the sandbox helper
// is malachi). Writable roots are readable anyway.
func defaultReadable(userHome string) []string {
	cc := newCanonicalizer()
	return defaultReadableWith(userHome, cc.canonical(userHome), cc)
}

func defaultReadableWith(userHome, canonHome string, cc *canonicalizer) []string {
	var out []string
	for _, rel := range []string{
		".cargo", ".rustup", ".nvm", ".pyenv", ".rbenv", ".asdf", ".volta", ".bun", ".deno",
		".local/bin", ".local/share/mise", ".local/share/pnpm", ".local/share/uv",
		".sdkman", ".gradle", ".m2", ".npm", ".nix-profile",
		".gitconfig", ".config/git", ".config/mise",
		"go/bin", "sdk", // sdk: Go toolchains from golang.org/dl
	} {
		out = append(out, filepath.Join(userHome, rel))
	}
	if dir, err := os.UserConfigDir(); err == nil {
		out = append(out, filepath.Join(dir, "go")) // go env -w settings
	}
	if gopath := os.Getenv("GOPATH"); gopath != "" {
		out = append(out, filepath.Join(filepath.SplitList(gopath)[0], "bin"))
	}
	for _, dir := range filepath.SplitList(os.Getenv("PATH")) {
		// A PATH entry naming the home directory itself would make the
		// confinement pointless; relative entries such as "." are skipped.
		if !filepath.IsAbs(dir) {
			continue
		}
		c := cc.canonical(dir)
		if c == canonHome {
			continue
		}
		inHomeDir := userHome != "" && within(filepath.Clean(dir), userHome)
		if !within(c, canonHome) && !inHomeDir {
			continue
		}
		if within(c, canonHome) {
			out = append(out, dir)
		}
		if root := goRootOf(dir); root != "" {
			out = append(out, root)
		}
	}
	if goroot := os.Getenv("GOROOT"); filepath.IsAbs(goroot) {
		out = append(out, goroot)
	}
	if exe, err := os.Executable(); err == nil {
		out = append(out, filepath.Dir(exe))
	}
	// Anything not under the home directory is readable already; keeping
	// those out keeps the list short enough to show.
	return slices.DeleteFunc(out, func(p string) bool {
		c := cc.canonical(p)
		return c == canonHome || !within(c, canonHome)
	})
}

// goRootOf returns the Go installation whose bin directory is dir, if it is
// one. go reads its standard library and tools from there, so a Go installed
// under the home directory (a CI runner's tool cache, a tarball unpacked in
// ~/go1.x) needs the whole installation, not just the bin on PATH.
func goRootOf(dir string) string {
	if filepath.Base(dir) != "bin" {
		return ""
	}
	root := filepath.Dir(dir)
	if st, err := os.Stat(filepath.Join(root, "src", "runtime")); err != nil || !st.IsDir() {
		return ""
	}
	return root
}

// defaultHidden are credential stores under the user's home directory.
var defaultHidden = []string{
	".ssh", ".gnupg", ".aws", ".azure", ".kube", ".docker/config.json",
	".config/gh", ".config/gcloud", ".config/op", ".password-store",
	".netrc", ".git-credentials", ".npmrc", ".pypirc",
	".cargo/credentials", ".cargo/credentials.toml", ".terraform.d/credentials.tfrc.json",
	// Repository passwords and signing keys. Maven and Gradle carry on
	// without these files when they cannot be read.
	".m2/settings.xml", ".m2/settings-security.xml", ".gradle/gradle.properties",
	"Library/Keychains",
}

func goModCache(userHome string) string {
	if v := os.Getenv("GOMODCACHE"); v != "" {
		return v
	}
	return goPathDir(userHome, "pkg", "mod")
}

// goSumDB is where go keeps what it last verified of the checksum database
// (the signed tree it has seen), beside the module cache but not in it, and
// not moved by GOMODCACHE. go reads it even offline, to check a module or a
// toolchain it switches to against the cache, and fails without it. A
// command can delete it, to be fetched again, but not forge it: it is a note
// go checks the database's signature on.
func goSumDB(userHome string) string { return goPathDir(userHome, "pkg", "sumdb") }

// goPathDir is a directory under the first GOPATH entry (GOPATH may list
// several; go's caches use the first), or "" without one.
func goPathDir(userHome string, elem ...string) string {
	gopath := os.Getenv("GOPATH")
	if gopath == "" && userHome != "" {
		gopath = filepath.Join(userHome, "go")
	}
	if gopath == "" {
		return ""
	}
	return filepath.Join(append([]string{filepath.SplitList(gopath)[0]}, elem...)...)
}

// Canonical resolves symlinks in the longest existing prefix of the absolute
// path p and appends the rest, so a path that does not exist yet compares
// correctly with existing ones (on macOS /var is a link to /private/var).
func Canonical(p string) string {
	p = filepath.Clean(p)
	rest := ""
	for {
		if r, err := filepath.EvalSymlinks(p); err == nil {
			return filepath.Join(r, rest)
		}
		parent := filepath.Dir(p)
		if parent == p {
			return filepath.Join(p, rest)
		}
		rest = filepath.Join(filepath.Base(p), rest)
		p = parent
	}
}

// within reports whether p is root or inside it. Both must be clean.
func within(p, root string) bool {
	if p == root || root == "/" {
		return true
	}
	return strings.HasPrefix(p, root+string(filepath.Separator))
}

// ErrDenied is wrapped by every error the checks return.
var ErrDenied = errors.New("blocked by the sandbox")

// HiddenAt reports the hidden path that covers the absolute path p, or "".
func (p Policy) HiddenAt(path string) string {
	if !p.Enabled {
		return ""
	}
	return p.HiddenAtCanonical(Canonical(path))
}

// HiddenAtCanonical is HiddenAt for a path already canonical, which saves
// resolving symlinks for every file of a directory walk.
func (p Policy) HiddenAtCanonical(c string) string {
	if !p.Enabled {
		return ""
	}
	for _, h := range p.Hidden {
		if within(c, h) {
			return h
		}
	}
	return ""
}

// PrivateAtCanonical reports the private directory that keeps the canonical
// path c from being read, or "" when c is outside every private directory or
// under a readable or writable root.
func (p Policy) PrivateAtCanonical(c string) string {
	if !p.Enabled {
		return ""
	}
	for _, priv := range p.Private {
		if !within(c, priv) {
			continue
		}
		for _, roots := range [][]string{p.Readable, p.Writable} {
			for _, r := range roots {
				if within(c, r) {
					return ""
				}
			}
		}
		return priv
	}
	return ""
}

// ReadableCanonical reports whether the canonical path c may be read.
func (p Policy) ReadableCanonical(c string) bool {
	return p.HiddenAtCanonical(c) == "" && p.PrivateAtCanonical(c) == ""
}

// CheckRead allows reading the absolute path unless it is hidden or in a
// private directory outside the readable roots. A symlink is judged by where
// it leads.
func (p Policy) CheckRead(path string) error {
	if !p.Enabled {
		return nil
	}
	return p.checkReadCanonical(path, Canonical(path))
}

// checkReadCanonical is CheckRead for path, whose canonical form is c.
func (p Policy) checkReadCanonical(path, c string) error {
	if h := p.HiddenAtCanonical(c); h != "" {
		return fmt.Errorf("%w: %s is hidden (%s); ask the user if access is needed", ErrDenied, path, h)
	}
	if p.PrivateAtCanonical(c) != "" {
		return fmt.Errorf("%w: %s is outside the readable directories; ask the user to add it as a read root if access is needed", ErrDenied, path)
	}
	return nil
}

// CheckWrite allows writing the absolute path if it is under a writable root
// and not hidden. A path that does not exist yet is judged by its nearest
// existing ancestor, so a symlinked directory cannot redirect a new file.
func (p Policy) CheckWrite(path string) error {
	if !p.Enabled {
		return nil
	}
	c := Canonical(path)
	if h := p.HiddenAtCanonical(c); h != "" {
		return fmt.Errorf("%w: %s is hidden (%s); ask the user if access is needed", ErrDenied, path, h)
	}
	for _, r := range p.VMReadOnly {
		if within(c, r) {
			return fmt.Errorf("%w: %s is in %s, which is read-only (the repository's git data, in VM mode in place)", ErrDenied, path, r)
		}
	}
	for _, w := range p.Writable {
		if within(c, w) {
			return nil
		}
	}
	return fmt.Errorf("%w: %s is outside the writable directories (the project, temp and build caches); ask the user if access is needed", ErrDenied, path)
}
