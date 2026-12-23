#!/bin/sh
# forgerun installer. It checks this machine, downloads the latest release,
# checks the setup with `forgerun doctor`, and runs it in the background as a
# worker or as everything on this machine. Where there's no ready-made binary
# it builds from source, installing what that needs (a C compiler, Go; Node
# for the web UI).
#
#   curl -fsSL https://raw.githubusercontent.com/depak7/forgerun/main/install.sh | sh
#
# Run it again to update: it gets the newest release and restarts, keeping your settings.
#
# Run it with FORGERUN_UNINSTALL=1 to remove forgerun instead: it stops the
# background service and asks before deleting your data.
#
# Every question can be answered ahead with a variable (needed without a terminal):
#   FORGERUN_ROLE=worker|serve        what this machine is for
#   FORGERUN_SERVER, FORGERUN_WORKER_TOKEN     the orchestrator, for a worker
#   CURSOR_API_KEY, CLAUDE_CODE_OAUTH_TOKEN, CODEX_API_KEY, OPENCODE_API_KEY, GITHUB_TOKEN
#   OPENROUTER_API_KEY, OPENAI_API_KEY, ANTHROPIC_API_KEY  pi / Prime Agent providers
#   GEMINI_API_KEY, XAI_API_KEY, PRIME_API_KEY             Prime Agent also
#   FORGERUN_SERVICE=yes|no           run it in the background, now and at boot (default yes)
#   FORGERUN_KEEP_AWAKE=yes|no        on a laptop: keep running with the lid closed (default no)
#   FORGERUN_SANDBOX=gvisor           on Linux without KVM: gVisor sandboxes (installs Docker + gVisor)
#   FORGERUN_DIR (~/forgerun), FORGERUN_REPO
#   FORGERUN_BRANCH=main              build this branch from source, not the latest release
#   FORGERUN_DOCTOR_FLAGS             extra flags for forgerun doctor, e.g. -quick
#   FORGERUN_UNINSTALL=1                remove forgerun from this machine
#   FORGERUN_DELETE_SETTINGS=yes|no     uninstall: delete ~/.forgerun-worker.env (default no)
#   FORGERUN_DELETE_DIR=yes|no          uninstall: delete FORGERUN_DIR (default no)
#   FORGERUN_RESTORE_SLEEP=yes|no       uninstall on a Mac: turn sleep back on (default yes)
# shellcheck disable=SC2034,SC2154 # variables set and read through eval in ask()
set -eu

REPO=${FORGERUN_REPO:-https://github.com/depak7/forgerun.git}
BRANCH=${FORGERUN_BRANCH:-main}
RELEASES=${REPO%.git}/releases
DIR=${FORGERUN_DIR:-$HOME/forgerun}
WORKER_ENV=$HOME/.forgerun-worker.env
LID_CONF=/etc/systemd/logind.conf.d/forgerun-lid.conf
LOCAL=$HOME/.local

say() { printf '\033[1;32m==>\033[0m %s\n' "$*"; }
note() { printf '    %s\n' "$*"; }
warn() { printf '\033[1;33mwarning:\033[0m %s\n' "$*" >&2; }
die() {
	printf '\033[1;31merror:\033[0m %s\n' "$*" >&2
	exit 1
}
have() { command -v "$1" >/dev/null 2>&1; }

# A terminal to ask on: with `curl | sh`, stdin is the script itself.
tty_ok() { [ -r /dev/tty ] && [ -w /dev/tty ] && (: </dev/tty) 2>/dev/null; }

# ask VAR "question" [default]: VAR from the environment, else the terminal.
ask() {
	eval "cur=\${$1:-}"
	if [ -n "$cur" ]; then return; fi
	if ! tty_ok; then
		[ -n "${3:-}" ] || die "set $1 (no terminal to ask on)"
		eval "$1=\$3"
		return
	fi
	printf '%s%s: ' "$2" "${3:+ [$3]}" >/dev/tty
	read -r ans </dev/tty || ans=
	eval "$1=\${ans:-\${3:-}}"
}

# ask_secret VAR "question": like ask, typed hidden; Enter skips it.
ask_secret() {
	eval "cur=\${$1:-}"
	if [ -n "$cur" ] || ! tty_ok; then return; fi
	printf '%s (Enter to skip): ' "$2" >/dev/tty
	stty -echo </dev/tty 2>/dev/null || true
	read -r ans </dev/tty || ans=
	stty echo </dev/tty 2>/dev/null || true
	printf '\n' >/dev/tty
	eval "$1=\$ans"
}

yes_no() { # yes_no VAR "question" default(yes|no)
	ask "$1" "$2 (yes/no)" "$3"
	eval "v=\$$1"
	case $v in y | Y | yes | YES | Yes) eval "$1=yes" ;; *) eval "$1=no" ;; esac
}

detect() {
	OS=$(uname -s)
	case $(uname -m) in
	x86_64 | amd64) ARCH=amd64 ;;
	aarch64 | arm64) ARCH=arm64 ;;
	*) die "unsupported CPU: $(uname -m) (forgerun runs on x86_64 and arm64)" ;;
	esac
	case $OS in
	Darwin)
		[ "$ARCH" = arm64 ] || die "this is an Intel Mac: microVMs need Apple Silicon. Run the worker on an Apple Silicon Mac or a Linux machine with KVM."
		GOOS=darwin
		;;
	Linux) GOOS=linux ;;
	*) die "unsupported system: $OS (forgerun runs on macOS and Linux)" ;;
	esac
	SUDO=
	if [ "$(id -u)" != 0 ]; then
		if have sudo; then SUDO=sudo; fi
	fi
}

# packages installs git and tar. On a Mac, Apple's tools bring a C compiler too.
packages() {
	if [ "$GOOS" = darwin ]; then
		if ! xcode-select -p >/dev/null 2>&1; then
			xcode-select --install 2>/dev/null || true
			die "installing Apple's Command Line Tools (git and a C compiler): finish it in the window that opened, then run this again"
		fi
		return
	fi
	install_missing git tar
}

# install_missing installs the tools named that aren't there yet, and only
# those: installing one that's already provided can conflict (Amazon Linux
# ships curl-minimal, and asking for curl fails).
install_missing() {
	missing=
	for t in "$@"; do have "$t" || missing="$missing $t"; done
	[ -z "$missing" ] && return
	say "installing:$missing"
	if [ "$(id -u)" != 0 ] && [ -z "$SUDO" ]; then die "need root or sudo to install:$missing"; fi
	if have apt-get; then
		# gcc and make come with build-essential (and the C library's headers).
		# shellcheck disable=SC2086
		pkgs=$(printf '%s\n' $missing | sed 's/^gcc$/build-essential/; s/^make$/build-essential/' | sort -u | tr '\n' ' ')
		# shellcheck disable=SC2086 # the package names are words
		$SUDO apt-get update -qq && $SUDO env DEBIAN_FRONTEND=noninteractive apt-get install -y -qq ca-certificates $pkgs >/dev/null
	elif have dnf; then
		# shellcheck disable=SC2086
		$SUDO dnf install -y -q $missing
	elif have yum; then
		# shellcheck disable=SC2086
		$SUDO yum install -y -q $missing
	elif have pacman; then
		# shellcheck disable=SC2086
		$SUDO pacman -Sy --noconfirm --needed $missing
	elif have zypper; then
		# shellcheck disable=SC2086
		$SUDO zypper -q install -y $missing
	else
		die "install these with your package manager, then run this again:$missing"
	fi
}

# kvm_access lets this user run microVMs: /dev/kvm belongs to the kvm group.
kvm_access() {
	[ "$GOOS" = linux ] && [ -e /dev/kvm ] && [ "${FORGERUN_SANDBOX:-}" != gvisor ] || return 0
	[ -r /dev/kvm ] && [ -w /dev/kvm ] && return 0
	[ -n "$SUDO" ] || die "your user can't use /dev/kvm: add it to the kvm group, then log out and back in"
	say "adding $(id -un) to the kvm group (to use /dev/kvm)"
	$SUDO usermod -aG kvm "$(id -un)"
	die "added you to the kvm group: log out and back in (or reboot), then run this again"
}

# gvisor_setup installs Docker and gVisor (runsc), registers runsc with
# Docker, and lets this user run docker: for machines without KVM.
gvisor_setup() {
	[ "${FORGERUN_SANDBOX:-}" = gvisor ] || return 0
	[ "$GOOS" = linux ] || die "gVisor sandboxes need Linux"
	if [ "$(id -u)" != 0 ] && [ -z "$SUDO" ]; then die "installing Docker and gVisor needs root or sudo"; fi
	if ! have docker; then
		say "installing Docker"
		if have apt-get; then
			$SUDO env DEBIAN_FRONTEND=noninteractive apt-get install -y -qq docker.io >/dev/null
		elif have dnf; then
			# "docker" on Amazon Linux and RHEL-likes, "moby-engine" on Fedora.
			$SUDO dnf install -y -q docker 2>/dev/null || $SUDO dnf install -y -q moby-engine
		elif have pacman; then
			$SUDO pacman -S --noconfirm --needed docker
		elif have zypper; then
			$SUDO zypper -q install -y docker
		else
			die "install Docker (https://docs.docker.com/engine/install/), then run this again"
		fi
	fi
	# shellcheck disable=SC2015 # Docker not starting here isn't fatal; configure_serve warns about it
	have systemctl && $SUDO systemctl enable --now docker >/dev/null 2>&1 || true
	if ! have runsc; then
		say "installing gVisor (runsc)"
		install_missing bzip2
		tmp=$(mktemp -d)
		url=https://storage.googleapis.com/gvisor/releases/release/latest/$(uname -m)
		(cd "$tmp" && curl -fsSLO "$url/gvisor.tar.bz2" && curl -fsSLO "$url/gvisor.tar.bz2.sha512" &&
			sha512sum -c gvisor.tar.bz2.sha512 >/dev/null) || die "couldn't download gVisor, or its checksum didn't match"
		$SUDO tar -xjf "$tmp/gvisor.tar.bz2" -C /usr/local/bin
		rm -rf "$tmp"
	fi
	# forgerun's own runtime entry: --overlay2=none keeps file changes where
	# docker commit (warm-start snapshots) sees them.
	if ! $SUDO docker info --format '{{json .Runtimes}}' 2>/dev/null | grep -q '"forgerun-runsc"'; then
		say "registering gVisor with Docker (runtime forgerun-runsc)"
		$SUDO runsc install --runtime=forgerun-runsc -- --overlay2=none >/dev/null
		$SUDO systemctl restart docker
	fi
	if ! docker info >/dev/null 2>&1; then
		say "adding $(id -un) to the docker group (to start sandboxes)"
		$SUDO usermod -aG docker "$(id -un)"
		die "added you to the docker group: log out and back in (or reboot), then run this again"
	fi
}

# latest_release sets TAG to the newest release's tag; empty when there's none
# or a branch was asked for. The page redirects to it, so no API limits apply.
latest_release() {
	TAG=
	[ -z "${FORGERUN_BRANCH:-}" ] || return 0
	url=$(curl -fsSLI -o /dev/null -w '%{url_effective}' "$RELEASES/latest" 2>/dev/null) || return 0
	case $url in */releases/tag/*) TAG=${url##*/} ;; esac
}

# source_code fetches forgerun at the latest release (TAG), or updates the
# copy that's there. It never moves a copy backwards: the database may already
# have the newer version's migrations. A copy that's ahead of the release, or
# has local changes, clears TAG and is built from source.
source_code() {
	latest_release
	if [ ! -d "$DIR/.git" ]; then
		say "downloading forgerun into $DIR"
		git clone -q --branch "$BRANCH" "$REPO" "$DIR"
		# Not clone --branch "$TAG": git warns that an annotated tag isn't a commit.
		[ -z "$TAG" ] || git -C "$DIR" checkout -q --detach "$TAG"
		return
	fi
	say "updating $DIR"
	git -C "$DIR" fetch -q --tags origin || die "couldn't fetch forgerun's updates into $DIR"
	if [ -n "$TAG" ] && git -C "$DIR" diff --quiet HEAD && git -C "$DIR" merge-base --is-ancestor HEAD "$TAG"; then
		git -C "$DIR" checkout -q --detach "$TAG"
		return
	fi
	TAG=
	# A release leaves no branch checked out, and there's nothing to pull into.
	if [ -n "${FORGERUN_BRANCH:-}" ] || ! git -C "$DIR" symbolic-ref -q HEAD >/dev/null; then
		git -C "$DIR" checkout -q "$BRANCH" || die "couldn't switch $DIR to $BRANCH (local changes?)"
	fi
	git -C "$DIR" pull -q --ff-only || die "couldn't update $DIR (local changes?): fix it or move it aside, then run this again"
}

# prebuilt installs the release's binary for this machine. It fails when there
# is none, or it can't run here (an old C library, say).
prebuilt() {
	[ -n "$TAG" ] || return 1
	file=forgerun-$GOOS-$ARCH.tar.gz
	tmp=$(mktemp -d)
	say "downloading forgerun $TAG"
	if curl -fsSL -o "$tmp/$file" "$RELEASES/download/$TAG/$file" &&
		curl -fsSL -o "$tmp/checksums.txt" "$RELEASES/download/$TAG/checksums.txt"; then
		sha256="sha256sum"
		have sha256sum || sha256="shasum -a 256"
		(cd "$tmp" && grep " $file\$" checksums.txt | $sha256 -c - >/dev/null 2>&1) ||
			die "$file doesn't match its checksum: not installing it. Run this again"
		tar -C "$tmp" -xzf "$tmp/$file"
		# With no arguments it prints its usage: enough to know it runs here.
		if "$tmp/forgerun" 2>&1 | grep -q '^usage:'; then
			mv -f "$tmp/forgerun" "$DIR/forgerun"
			rm -rf "$tmp"
			return 0
		fi
	fi
	rm -rf "$tmp"
	note "no ready-made binary runs on this machine: building from source"
	return 1
}

# go_tool makes sure Go is there. Go 1.21 or later is enough: it fetches the
# exact version go.mod asks for by itself.
go_tool() {
	PATH=$LOCAL/go/bin:$PATH
	if have go; then
		minor=$(go env GOVERSION 2>/dev/null | sed -n 's/^go1\.\([0-9]*\).*/\1/p')
		if [ -n "$minor" ] && [ "$minor" -ge 21 ]; then return; fi
	fi
	want=$(sed -n 's/^go \([0-9.]*\)$/\1/p' "$DIR/go.mod")
	say "installing Go $want into $LOCAL/go"
	mkdir -p "$LOCAL"
	rm -rf "$LOCAL/go"
	curl -fsSL "https://go.dev/dl/go$want.$GOOS-$ARCH.tar.gz" | tar -C "$LOCAL" -xz
	add_to_path "$LOCAL/go/bin"
}

# node_tool makes sure Node 20+ is there, for building the web UI.
node_tool() {
	PATH=$LOCAL/node/bin:$PATH
	if have node && [ "$(node -p 'process.versions.node.split(".")[0]' 2>/dev/null || echo 0)" -ge 20 ]; then return; fi
	case $ARCH in amd64) narch=x64 ;; *) narch=arm64 ;; esac
	base=https://nodejs.org/dist/latest-v22.x
	file=$(curl -fsSL "$base/SHASUMS256.txt" | sed -n "s/.*  \(node-v[0-9.]*-$GOOS-$narch\.tar\.gz\)$/\1/p")
	[ -n "$file" ] || die "couldn't find a Node 22 download for $GOOS-$narch"
	say "installing Node (${file%.tar.gz}) into $LOCAL/node"
	mkdir -p "$LOCAL"
	rm -rf "$LOCAL/node"
	curl -fsSL "$base/$file" | tar -C "$LOCAL" -xz
	mv "$LOCAL/${file%.tar.gz}" "$LOCAL/node"
	add_to_path "$LOCAL/node/bin"
}

add_to_path() {
	profile=$HOME/.profile
	[ "$GOOS" = darwin ] && profile=$HOME/.zprofile
	line="export PATH=\"$1:\$PATH\""
	grep -qsF "$line" "$profile" || printf '\n%s\n' "$line" >>"$profile"
}

build() {
	if prebuilt; then return; fi
	[ "$GOOS" = darwin ] || install_missing gcc make # Go builds forgerun with cgo
	go_tool
	if [ "$ROLE" = serve ]; then node_tool; fi
	say "building forgerun"
	if [ "$ROLE" = serve ]; then
		(cd "$DIR" && make build >/dev/null)
	else
		(cd "$DIR" && go build -o forgerun ./cmd/forgerun)
	fi
}

# set_env FILE KEY: writes KEY's current value into FILE as KEY='value',
# replacing its line. Quoted, the file is safe to source; the value goes
# through awk's environment, never a pattern, so no character can break it.
set_env() {
	eval "val=\${$2:-}"
	[ -n "$val" ] || return 0
	case $val in *"'"*) die "$2 contains a single quote: put it in $1 yourself" ;; esac
	tmp="$1.tmp.$$"
	(umask 077 && K="$2" V="'$val'" awk 'BEGIN { k = ENVIRON["K"]; v = ENVIRON["V"] }
		$0 ~ "^" k "=" { if (!done) print k "=" v; done = 1; next } { print }
		END { if (!done) print k "=" v }' "$1" >"$tmp")
	cat "$tmp" >"$1" # rewritten in place: the file keeps its owner-only mode
	rm -f "$tmp"
}

# questions asks everything up front, so the long part runs unattended and
# nothing it runs (apt, say) can swallow an answer typed ahead.
questions() {
	if [ "$ROLE" = worker ]; then
		ENV_FILE=$WORKER_ENV
	else
		ENV_FILE=$DIR/.env
	fi
	if [ -f "$ENV_FILE" ]; then
		NEW_SETTINGS=no
	else
		NEW_SETTINGS=yes
		if [ "$ROLE" = worker ]; then
			ask FORGERUN_SERVER "The orchestrator's address, e.g. https://forgerun.example.com"
			[ -n "$FORGERUN_SERVER" ] || die "a worker needs FORGERUN_SERVER"
			ask_secret FORGERUN_WORKER_TOKEN "Its worker token (the orchestrator's FORGERUN_WORKER_TOKEN)"
			[ -n "${FORGERUN_WORKER_TOKEN:-}" ] || die "a worker needs FORGERUN_WORKER_TOKEN"
		else
			ask_secret GITHUB_TOKEN "A GitHub token that can push to your repos (fine-grained: Contents and Pull requests read/write)"
		fi
		agent_keys
	fi
	if [ "$GOOS" = linux ] && [ ! -e /dev/kvm ] && [ -z "${FORGERUN_SANDBOX:-}" ]; then
		note "This machine has no KVM, so microVMs can't run here. forgerun can use gVisor"
		note "sandboxes instead (Docker with gVisor's own kernel between the agent and the host)."
		yes_no use_gvisor "Install Docker and gVisor (needs sudo) and use them?" yes
		[ "$use_gvisor" = yes ] || die "no sandbox to run agents in: use a machine with KVM, or answer yes"
		FORGERUN_SANDBOX=gvisor
	fi
	yes_no FORGERUN_SERVICE "Run it in the background, now and at every boot?" yes
	if [ "$FORGERUN_SERVICE" = yes ] && laptop && ! awake_set; then
		yes_no FORGERUN_KEEP_AWAKE "This is a laptop: keep forgerun running with the lid closed (needs sudo)?" no
	fi
	say "thanks: the rest runs by itself"
}

configure_worker() {
	if [ "$NEW_SETTINGS" = no ]; then
		say "keeping the settings in $ENV_FILE (edit it to change them)"
		set_env "$ENV_FILE" FORGERUN_SANDBOX
		return
	fi
	(umask 077 && : >"$ENV_FILE")
	for k in FORGERUN_SERVER FORGERUN_WORKER_TOKEN FORGERUN_SANDBOX CURSOR_API_KEY CLAUDE_CODE_OAUTH_TOKEN CODEX_API_KEY OPENCODE_API_KEY OPENROUTER_API_KEY OPENAI_API_KEY ANTHROPIC_API_KEY GEMINI_API_KEY XAI_API_KEY PRIME_API_KEY; do
		set_env "$ENV_FILE" "$k"
	done
	say "saved the settings to $ENV_FILE (only you can read it)"
}

configure_serve() {
	if [ "$NEW_SETTINGS" = no ]; then
		say "keeping the settings in $ENV_FILE (edit it to change them)"
		set_env "$ENV_FILE" FORGERUN_SANDBOX
	else
		(umask 077 && cp "$DIR/.env.example" "$ENV_FILE")
		for k in GITHUB_TOKEN FORGERUN_SANDBOX CURSOR_API_KEY CLAUDE_CODE_OAUTH_TOKEN CODEX_API_KEY OPENCODE_API_KEY OPENROUTER_API_KEY OPENAI_API_KEY ANTHROPIC_API_KEY GEMINI_API_KEY XAI_API_KEY PRIME_API_KEY; do
			set_env "$ENV_FILE" "$k"
		done
		say "saved the settings to $ENV_FILE (only you can read it)"
	fi
	if have docker && docker info >/dev/null 2>&1; then
		say "starting Postgres (docker compose)"
		(cd "$DIR" && docker compose up -d --wait >/dev/null)
	else
		warn "Docker isn't running: forgerun keeps its data in Postgres. Install or start Docker, then: cd $DIR && docker compose up -d"
	fi
}

# agent_keys asks which agents you'll use, then only their keys. Without a
# terminal, the keys come from the environment.
agent_keys() {
	tty_ok || return 0
	printf '\nWhich coding agents will you use? Their numbers, e.g. 1 4\n  1) Cursor\n  2) Claude Code\n  3) OpenAI Codex (ChatGPT subscription login or API key)\n  4) OpenCode (its free models need no key)\n  5) pi (models from OpenRouter, OpenAI or Anthropic)\n  6) Prime Agent (OpenRouter, OpenAI, Anthropic, Gemini, xAI, Prime Inference)\n' >/dev/tty
	ask agents "Agents" "1 2 3 4 5 6"
	# shellcheck disable=SC2086 # the numbers are words
	for a in $(echo $agents | tr , ' '); do
		case $a in
		1) ask_secret CURSOR_API_KEY "CURSOR_API_KEY (Cursor)" ;;
		2) ask_secret CLAUDE_CODE_OAUTH_TOKEN "CLAUDE_CODE_OAUTH_TOKEN (Claude Code: the output of claude setup-token)" ;;
		3)
			codex_default=subscription
			[ -z "${CODEX_API_KEY:-}" ] || codex_default=api-key
			ask codex_auth "Codex sign-in method (subscription/api-key)" "$codex_default"
			case $codex_auth in
				a | api | api-key) ask_secret CODEX_API_KEY "CODEX_API_KEY (OpenAI API billing for Codex CLI)" ;;
				*) CODEX_LOGIN=yes; say "Forgerun will open ChatGPT device sign-in after installation; enable device authorization in ChatGPT settings first" ;;
			esac
			;;
		4) ask_secret OPENCODE_API_KEY "OPENCODE_API_KEY (OpenCode's paid models; its free ones need none)" ;;
		5 | 6) providers_wanted=yes ;;
		*) warn "no agent $a: skipped" ;;
		esac
	done
	[ -z "${providers_wanted:-}" ] || provider_keys
}

# provider_keys asks once which model providers pi and Prime Agent will use,
# then each one's API key: a key serves every agent that supports its
# provider. Subscription logins can't be used (their tokens refresh inside
# the sandbox).
provider_keys() {
	printf '\npi / Prime Agent: which model providers? Their numbers, e.g. 1 4\n  1) OpenRouter (many providers'"'"' models with one key)\n  2) OpenAI\n  3) Anthropic\n  4) Google Gemini (Prime Agent only)\n  5) xAI (Prime Agent only)\n  6) Prime Inference (Prime Agent only)\n' >/dev/tty
	ask providers "Providers" 1
	# shellcheck disable=SC2086
	for p in $(echo $providers | tr , ' '); do
		case $p in
		1) ask_secret OPENROUTER_API_KEY "OPENROUTER_API_KEY (from openrouter.ai/keys)" ;;
		2) ask_secret OPENAI_API_KEY "OPENAI_API_KEY (an OpenAI API key, not a ChatGPT login)" ;;
		3) ask_secret ANTHROPIC_API_KEY "ANTHROPIC_API_KEY (an Anthropic API key, from console.anthropic.com)" ;;
		4) ask_secret GEMINI_API_KEY "GEMINI_API_KEY (from aistudio.google.com / Google AI Studio)" ;;
		5) ask_secret XAI_API_KEY "XAI_API_KEY (from console.x.ai)" ;;
		6) ask_secret PRIME_API_KEY "PRIME_API_KEY (Prime Inference, from app.primeintellect.ai)" ;;
		*) warn "no provider $p: skipped" ;;
		esac
	done
}

check() {
	say "checking the setup (forgerun doctor)"
	# shellcheck disable=SC2086 # the flags are words
	if ! "$DIR/forgerun" doctor -role "$ROLE" -env "$ENV_FILE" ${FORGERUN_DOCTOR_FLAGS:-}; then
		printf '\n'
		die "fix the problems above, then run this installer again (or: $DIR/forgerun doctor -env $ENV_FILE)"
	fi
}

# service runs forgerun in the background, now and at every boot, and
# restarts it if it stops.
service() {
	name=forgerun-$ROLE
	if [ "$GOOS" = darwin ]; then
		label=dev.forgerun.$ROLE
		plist=$HOME/Library/LaunchAgents/$label.plist
		log=$HOME/Library/Logs/$name.log
		mkdir -p "$HOME/Library/LaunchAgents" "$HOME/Library/Logs"
		# caffeinate -i keeps the Mac from sleeping while it runs.
		cat >"$plist" <<EOF
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>Label</key><string>$label</string>
	<key>ProgramArguments</key>
	<array>
		<string>/usr/bin/caffeinate</string><string>-i</string>
		<string>/bin/sh</string><string>-c</string>
		<string>set -a; . "$ENV_FILE"; set +a; exec "$DIR/forgerun" $ROLE</string>
	</array>
	<key>WorkingDirectory</key><string>$DIR</string>
	<key>RunAtLoad</key><true/>
	<key>KeepAlive</key><true/>
	<key>StandardOutPath</key><string>$log</string>
	<key>StandardErrorPath</key><string>$log</string>
</dict>
</plist>
EOF
		launchctl bootout "gui/$(id -u)/$label" 2>/dev/null || true
		launchctl bootstrap "gui/$(id -u)" "$plist"
		say "running in the background (launchd: $label)"
		note "logs:    tail -f $log"
		note "stop:    launchctl bootout gui/$(id -u)/$label"
		return
	fi
	if ! have systemctl || ! systemctl --user show-environment >/dev/null 2>&1; then
		warn "no systemd user session here: start it yourself with"
		note "set -a && . $ENV_FILE && set +a && $DIR/forgerun $ROLE"
		return
	fi
	unit=$HOME/.config/systemd/user/$name.service
	mkdir -p "$(dirname "$unit")"
	cat >"$unit" <<EOF
[Unit]
Description=forgerun $ROLE
After=network-online.target

[Service]
EnvironmentFile=$ENV_FILE
WorkingDirectory=$DIR
ExecStart="$DIR/forgerun" $ROLE
Restart=on-failure
RestartSec=5

[Install]
WantedBy=default.target
EOF
	systemctl --user daemon-reload
	systemctl --user enable -q "$name"
	systemctl --user restart "$name"
	# Keep it running after you log out, and start it at boot.
	loginctl enable-linger "$(id -un)" 2>/dev/null || $SUDO loginctl enable-linger "$(id -un)" 2>/dev/null ||
		warn "couldn't enable lingering: it stops when you log out (sudo loginctl enable-linger $(id -un))"
	say "running in the background (systemd: $name)"
	note "logs:    journalctl --user -u $name -f"
	note "stop:    systemctl --user stop $name"
}

# laptop reports whether this machine has a lid or a battery.
laptop() {
	if [ "$GOOS" = darwin ]; then
		pmset -g batt 2>/dev/null | grep -q InternalBattery
	else
		[ -d /proc/acpi/button/lid ] || ls /sys/class/power_supply/BAT* >/dev/null 2>&1
	fi
}

# awake_set reports whether closing the lid already leaves this machine awake.
awake_set() {
	if [ "$GOOS" = darwin ]; then
		pmset -g 2>/dev/null | grep -Eq 'SleepDisabled[[:space:]]+1'
	else
		[ -f "$LID_CONF" ]
	fi
}

# keep_awake stops a laptop sleeping when its lid closes, so forgerun keeps
# running (a sleeping machine runs nothing). On Linux it's a logind drop-in;
# on a Mac, pmset disablesleep, which stops all sleep, not only the lid's.
keep_awake() {
	laptop || return 0
	if awake_set; then
		note "the lid closing leaves this machine awake, so forgerun keeps running"
		return
	fi
	if [ "${FORGERUN_KEEP_AWAKE:-no}" != yes ]; then
		note "on a laptop it stops while the lid is closed. To keep it running: run this installer again with FORGERUN_KEEP_AWAKE=yes"
		return
	fi
	if [ "$(id -u)" != 0 ] && [ -z "$SUDO" ]; then
		warn "keeping the laptop awake with the lid closed needs sudo, and there's none here"
		return
	fi
	if [ "$GOOS" = darwin ]; then
		$SUDO pmset -a disablesleep 1 || { warn "couldn't turn sleep off (sudo pmset -a disablesleep 1)"; return; }
		say "this Mac no longer sleeps, lid closed or not (undo: sudo pmset -a disablesleep 0)"
		return
	fi
	$SUDO mkdir -p "$(dirname "$LID_CONF")"
	$SUDO tee "$LID_CONF" >/dev/null <<EOF || { warn "couldn't write $LID_CONF"; return; }
# Written by the forgerun installer: closing the lid leaves the machine on,
# so forgerun keeps running. Delete this file to undo.
[Login]
HandleLidSwitch=ignore
HandleLidSwitchExternalPower=ignore
EOF
	# Reload, never restart: restarting logind can end the desktop session.
	if $SUDO systemctl reload systemd-logind 2>/dev/null; then
		say "closing the lid now leaves this machine on (undo: sudo rm $LID_CONF)"
	else
		say "closing the lid will leave this machine on after a reboot (undo: sudo rm $LID_CONF)"
	fi
}

# lid_restore undoes keep_awake, for uninstall.
lid_restore() {
	awake_set || return 0
	if [ "$GOOS" = darwin ]; then
		# pmset has no owner: ask, since someone else may have turned sleep off.
		yes_no FORGERUN_RESTORE_SLEEP "Sleep is turned off on this Mac (the installer does this to keep forgerun running). Turn it back on?" yes
		if [ "$FORGERUN_RESTORE_SLEEP" != yes ]; then
			note "sleep stays off (undo: sudo pmset -a disablesleep 0)"
		elif $SUDO pmset -a disablesleep 0; then
			say "sleep is back on"
		else
			warn "couldn't turn sleep back on: sudo pmset -a disablesleep 0"
		fi
		return
	fi
	if $SUDO rm -f "$LID_CONF"; then
		$SUDO systemctl reload systemd-logind 2>/dev/null || true
		say "closing the lid suspends this machine again (deleted $LID_CONF)"
	else
		warn "couldn't delete $LID_CONF: sudo rm $LID_CONF"
	fi
}

# uninstall removes forgerun from this machine: it stops the background
# service and deletes its unit file or plist, then asks before deleting the
# settings file and DIR. Go, Node and microsandbox's data stay. It fails
# closed: when a service can't be confirmed stopped, nothing is deleted.
uninstall() {
	found=no
	stop_failed=no
	for role in worker serve; do
		if [ "$GOOS" = darwin ]; then
			label=dev.forgerun.$role
			plist=$HOME/Library/LaunchAgents/$label.plist
			log=$HOME/Library/Logs/forgerun-$role.log
			if [ -f "$plist" ]; then
				found=yes
				say "stopping the $role service (launchd: $label)"
				if launchctl bootout "gui/$(id -u)/$label" 2>/dev/null; then
					rm -f "$plist" "$log"
				else
					# bootout also fails when the service simply isn't loaded.
					# Proceed only on a known not-found answer: any other error
					# leaves everything alone.
					out=$(launchctl print "gui/$(id -u)/$label" 2>&1 || true)
					case $out in
					*"Could not find service"*) rm -f "$plist" "$log" ;;
					*)
						warn "couldn't stop $label: it may still be running"
						stop_failed=yes ;;
					esac
				fi
			fi
		else
			name=forgerun-$role
			unit=$HOME/.config/systemd/user/$name.service
			if [ -f "$unit" ]; then
				found=yes
				if have systemctl && systemctl --user show-environment >/dev/null 2>&1; then
					say "stopping the $role service (systemd: $name)"
					if systemctl --user disable --now "$name" 2>/dev/null; then
						rm -f "$unit"
						systemctl --user daemon-reload 2>/dev/null || true
					else
						# A failed disable --now can still mean stopped. Proceed only
						# on a known-inactive state: any other answer, including an
						# error, leaves everything alone.
						state=$(systemctl --user is-active "$name" 2>/dev/null || true)
						if [ "$state" = inactive ]; then
							rm -f "$unit"
							systemctl --user daemon-reload 2>/dev/null || true
						else
							warn "couldn't stop $name (state: ${state:-unknown}): it may still be running"
							stop_failed=yes
						fi
					fi
				else
					warn "no systemd user session here: can't check whether $name is running"
					stop_failed=yes
				fi
			fi
		fi
	done
	if [ "$stop_failed" = yes ]; then
		die "a forgerun service may still be running, so no data was deleted. Stop it (see the warnings above), then run this again"
	fi
	[ "$found" = yes ] || note "no background service found (nothing to stop)"
	lid_restore

	# The worker's settings live outside DIR; serve's .env is inside it, so it
	# goes with DIR's question below rather than asking twice.
	if [ -f "$WORKER_ENV" ]; then
		yes_no FORGERUN_DELETE_SETTINGS "Delete the settings file $WORKER_ENV (your worker token and agent keys)?" no
		if [ "$FORGERUN_DELETE_SETTINGS" = yes ]; then
			rm -f "$WORKER_ENV"
			say "deleted $WORKER_ENV"
		else
			note "keeping $WORKER_ENV (delete it yourself when you're sure)"
		fi
	fi

	dir=$DIR
	while [ "$dir" != "${dir%/}" ]; do dir=${dir%/}; done
	home=$HOME
	while [ "$home" != "${home%/}" ]; do home=${home%/}; done
	[ -n "$home" ] || home=/
	case $dir in "" | / | "$home") die "not deleting $dir: set FORGERUN_DIR to forgerun's own directory" ;; esac
	serve_data=no
	if [ -L "$dir" ]; then
		warn "not deleting $dir: it's a symlink (remove it yourself)"
	elif [ -d "$dir" ]; then
		real=$(cd "$dir" 2>/dev/null && pwd -P) || die "can't enter $dir"
		home_real=$(cd "$home" 2>/dev/null && pwd -P) || home_real=$home
		case $real in / | "$home" | "$home_real") die "not deleting $dir: it resolves to $real" ;; esac
		what=$dir
		if [ -f "$dir/.env" ]; then
			serve_data=yes
			what="$dir, including its .env settings file"
		fi
		yes_no FORGERUN_DELETE_DIR "Delete $what?" no
		if [ "$FORGERUN_DELETE_DIR" = yes ]; then
			rm -rf "$dir"
			say "deleted $dir"
		else
			note "keeping $dir (delete it yourself when you're sure)"
		fi
	fi

	say "forgerun is uninstalled"
	msb=${MSB_HOME:-$HOME/.microsandbox}
	note "left alone: your Go and Node toolchains and microsandbox's data ($msb)"
	if [ "$serve_data" = yes ]; then
		note "Docker, and the Postgres container and volume forgerun used, were left alone too"
	fi
}

main() {
	detect
	say "forgerun installer ($GOOS/$ARCH)"
	if [ "${FORGERUN_UNINSTALL:-}" = 1 ]; then
		uninstall
		return
	fi
	if [ -z "${FORGERUN_ROLE:-}" ] && tty_ok; then
		printf '\nWhat is this machine for?\n  1) a worker: runs the microVMs for a forgerun server elsewhere\n  2) everything here: the web UI, the database and the VMs\n' >/dev/tty
		ask choice "Choose" 1
		case $choice in 2 | serve) FORGERUN_ROLE=serve ;; *) FORGERUN_ROLE=worker ;; esac
	fi
	ROLE=${FORGERUN_ROLE:-}
	case $ROLE in worker | serve) ;; *) die "set FORGERUN_ROLE to worker or serve" ;; esac

	questions
	packages
	kvm_access
	gvisor_setup
	source_code
	build
	if [ "$ROLE" = worker ]; then configure_worker; else configure_serve; fi
	if [ "${CODEX_LOGIN:-}" = yes ]; then
		if ! "$DIR/forgerun" codex login; then
			warn "Codex sign-in did not complete; finish it later with: $DIR/forgerun codex login"
		fi
	fi
	check
	if [ "$FORGERUN_SERVICE" = yes ]; then
		service
		keep_awake
	else
		say "to start it: set -a && . $ENV_FILE && set +a && $DIR/forgerun $ROLE"
	fi
	if [ "$ROLE" = serve ]; then note "open http://localhost:8080 locally; Doctor shows your Tailscale address for private remote access"; fi
	note "check the setup any time: $DIR/forgerun doctor -env $ENV_FILE"
	note "update: run this installer again"
}

main "$@"
