#!/usr/bin/env bash
# Multica installer — installs the CLI and optionally provisions a self-host server.
#
# Install / upgrade CLI only:
#   curl -fsSL https://raw.githubusercontent.com/multica-ai/multica/main/scripts/install.sh | bash
#
# Install CLI + provision self-host server:
#   curl -fsSL https://raw.githubusercontent.com/multica-ai/multica/main/scripts/install.sh | bash -s -- --with-server
#
# After installation, run `multica setup` to configure your environment.
#
set -euo pipefail

# ---------------------------------------------------------------------------
# Configuration
# ---------------------------------------------------------------------------
UPSTREAM_REPO="multica-ai/multica"
REPO_SLUG="${MULTICA_GITHUB_REPO:-$UPSTREAM_REPO}"
REPO_URL="https://github.com/${REPO_SLUG}.git"
REPO_WEB_URL="https://github.com/${REPO_SLUG}"  # without .git, for GitHub web APIs
INSTALL_DIR="${MULTICA_INSTALL_DIR:-$HOME/.multica/server}"
BREW_PACKAGE="multica-ai/tap/multica"
DEFAULT_BRANCH="${MULTICA_GITHUB_BRANCH:-main}"
UPDATE_PERMISSION_DOCS="https://multica.ai/docs/troubleshooting#cli-update-fails-with-permission-denied"

# Host ports Compose reported after `up -d`; set by setup_server and reused by
# the summary so the health check and the printed URLs cannot diverge.
SELFHOST_BACKEND_PORT=""
SELFHOST_FRONTEND_PORT=""

# Result of setup_server's health check; the summary reports backend readiness
# from it instead of assuming the stack answered.
SELFHOST_BACKEND_READY=false

# Set when the CLI went to a directory the calling shell does not have on PATH.
# This script cannot change its parent shell, so the summary prints the step.
PATH_STEP_DIR=""

# Colors (disabled when not a terminal)
if [ -t 1 ] || [ -t 2 ]; then
  BOLD='\033[1m'
  GREEN='\033[0;32m'
  YELLOW='\033[0;33m'
  RED='\033[0;31m'
  CYAN='\033[0;36m'
  RESET='\033[0m'
else
  BOLD='' GREEN='' YELLOW='' RED='' CYAN='' RESET=''
fi

# ---------------------------------------------------------------------------
# Helpers
# ---------------------------------------------------------------------------
info()  { printf "${BOLD}${CYAN}==> %s${RESET}\n" "$*"; }
ok()    { printf "${BOLD}${GREEN}✓ %s${RESET}\n" "$*"; }
warn()  { printf "${BOLD}${YELLOW}⚠ %s${RESET}\n" "$*" >&2; }
fail()  { printf "${BOLD}${RED}✗ %s${RESET}\n" "$*" >&2; exit 1; }

command_exists() { command -v "$1" >/dev/null 2>&1; }

should_skip_brew() {
  if [ "${MULTICA_SKIP_BREW:-}" = "1" ]; then
    return 0
  fi
  [ "$REPO_SLUG" != "$UPSTREAM_REPO" ]
}

install_script_name() {
  if [ "$REPO_SLUG" = "$UPSTREAM_REPO" ]; then
    printf "install.sh"
  else
    printf "install-fork.sh"
  fi
}

install_ps_script_name() {
  if [ "$REPO_SLUG" = "$UPSTREAM_REPO" ]; then
    printf "install.ps1"
  else
    printf "install-fork.ps1"
  fi
}

install_script_url() {
  printf "https://raw.githubusercontent.com/%s/%s/scripts/%s" \
    "$REPO_SLUG" "$DEFAULT_BRANCH" "$(install_script_name)"
}

running_in_ssh_session() {
  [ -n "${SSH_CONNECTION:-}" ] || [ -n "${SSH_CLIENT:-}" ] || [ -n "${SSH_TTY:-}" ]
}

print_remote_server_token_hint() {
  if ! running_in_ssh_session; then
    return
  fi

  printf "  ${BOLD}Looks like a remote/SSH session.${RESET} Browser login may not be able to call back to this machine's localhost.\n"
  printf "  Token login is usually simpler here:\n"
  printf "     1. On your local computer, open ${CYAN}https://multica.ai/settings?tab=tokens${RESET}\n"
  printf "        and create a token under ${BOLD}Settings > API Tokens${RESET}.\n"
  printf "     2. On this server, run:\n"
  printf "        ${CYAN}multica login --token <YOUR_TOKEN>${RESET}\n"
  printf "        ${CYAN}multica daemon start${RESET}\n"
  printf "\n"
}

# Host port Docker Compose actually published for a service.
#
# This is the only authority. Compose's interpolation gives the calling process
# environment precedence over .env, so an ambient PORT / BACKEND_PORT / API_PORT
# / SERVER_PORT / FRONTEND_PORT moves the published port without touching the
# file. Re-deriving the port from .env alone made the installer probe and print
# a port the stack was never published on (#6145). Must be called from the
# installation directory, after `up -d`.
compose_published_port() {
  local service=$1 container_port=$2 published

  published="$(docker compose -f docker-compose.selfhost.yml port "$service" "$container_port" 2>/dev/null | tail -n 1)"
  published="${published##*:}"
  published="${published%$'\r'}"

  case "$published" in
    "" | *[!0-9]*) return 1 ;;
  esac

  printf "%s" "$published"
}

persist_fork_github_repo() {
  if [ "$REPO_SLUG" = "$UPSTREAM_REPO" ]; then
    return 0
  fi

  local config_dir="$HOME/.multica"
  local config_file="$config_dir/config.json"
  mkdir -p "$config_dir"

  if command_exists python3; then
    if python3 - "$REPO_SLUG" "$config_file" <<'PY'
import json, os, sys

repo, path = sys.argv[1], sys.argv[2]
cfg = {}
if os.path.exists(path):
    with open(path) as f:
        cfg = json.load(f)
cfg["github_repo"] = repo
with open(path, "w") as f:
    json.dump(cfg, f, indent=2)
    f.write("\n")
os.chmod(path, 0o600)
PY
    then
      return 0
    fi
    warn "Could not merge github_repo with python3; trying jq or sed fallback"
  fi

  if [ ! -f "$config_file" ]; then
    printf '{\n  "github_repo": "%s"\n}\n' "$REPO_SLUG" >"$config_file"
    chmod 600 "$config_file"
    return 0
  fi

  if command_exists jq; then
    local tmp_file
    tmp_file="$(mktemp)"
    if jq --arg repo "$REPO_SLUG" '.github_repo = $repo' "$config_file" >"$tmp_file"; then
      mv "$tmp_file" "$config_file"
      chmod 600 "$config_file"
      return 0
    fi
    rm -f "$tmp_file"
  fi

  if grep -q '"github_repo"[[:space:]]*:' "$config_file" 2>/dev/null; then
    if [ "$(uname -s)" = "Darwin" ]; then
      sed -i '' "s|\"github_repo\"[[:space:]]*:[[:space:]]*\"[^\"]*\"|\"github_repo\": \"${REPO_SLUG}\"|" "$config_file"
    else
      sed -i "s|\"github_repo\"[[:space:]]*:[[:space:]]*\"[^\"]*\"|\"github_repo\": \"${REPO_SLUG}\"|" "$config_file"
    fi
    chmod 600 "$config_file"
    return 0
  fi

  warn "Could not persist fork GitHub repo to ~/.multica/config.json (install python3 or jq to merge with existing config)"
}

set_env_file_value() {
  local file="$1"
  local key="$2"
  local value="$3"
  local line="${key}=${value}"

  if grep -qE "^${key}=" "$file" 2>/dev/null; then
    if [ "$(uname -s)" = "Darwin" ]; then
      sed -i '' "s|^${key}=.*|${line}|" "$file"
    else
      sed -i "s|^${key}=.*|${line}|" "$file"
    fi
    return 0
  fi

  if grep -qE "^# ${key}=" "$file" 2>/dev/null; then
    if [ "$(uname -s)" = "Darwin" ]; then
      sed -i '' "s|^# ${key}=.*|${line}|" "$file"
    else
      sed -i "s|^# ${key}=.*|${line}|" "$file"
    fi
    return 0
  fi

  printf '%s\n' "$line" >>"$file"
}

patch_fork_selfhost_env() {
  local env_file="${1:-.env}"
  if [ "$REPO_SLUG" = "$UPSTREAM_REPO" ]; then
    return 0
  fi

  local owner="${REPO_SLUG%%/*}"
  local owner_lower
  owner_lower="$(printf '%s' "$owner" | tr '[:upper:]' '[:lower:]')"

  set_env_file_value "$env_file" "MULTICA_GITHUB_REPO" "$REPO_SLUG"
  set_env_file_value "$env_file" "MULTICA_GITHUB_BRANCH" "$DEFAULT_BRANCH"
  set_env_file_value "$env_file" "MULTICA_BACKEND_IMAGE" "ghcr.io/${owner_lower}/multica-backend"
  set_env_file_value "$env_file" "MULTICA_WEB_IMAGE" "ghcr.io/${owner_lower}/multica-web"

  local image_tag
  image_tag=$(get_latest_version)
  if [ -n "$image_tag" ]; then
    set_env_file_value "$env_file" "MULTICA_IMAGE_TAG" "$image_tag"
  fi
}

# Host port the compose file is configured to publish for a container port,
# resolved by Compose itself (`docker compose config`) so it follows the same
# environment-over-.env precedence as `up`. Only used by the occupied-port
# preflight below; returns non-zero when Compose cannot resolve it, in which
# case the preflight is skipped and `up` behaves as before. Must be called from
# the installation directory.
compose_configured_port() {
  local container_port=$1 configured

  configured="$(docker compose -f docker-compose.selfhost.yml config --format json 2>/dev/null |
    awk -v target="$container_port" '
      /"target":/ { t = $0; gsub(/[^0-9]/, "", t); next }
      /"published":/ {
        p = $0; gsub(/[^0-9]/, "", p)
        if (t == target && p != "") { print p; exit }
      }
    ' || true)"

  case "$configured" in
    "" | *[!0-9]*) return 1 ;;
  esac

  printf "%s" "$configured"
}

# True when something already accepts connections on 127.0.0.1:<port>, the
# address the self-host stack publishes on. Uses bash's /dev/tcp so no extra
# tool (lsof / ss / netstat) is needed; where that is unavailable the port is
# simply treated as free.
host_port_in_use() {
  (exec 3<>"/dev/tcp/127.0.0.1/$1") 2>/dev/null
}

# Fail early, with a fix the user can act on, when this machine's Docker Compose
# cannot run the self-host stack. Without this, a missing Compose v2 plugin or a
# Compose release too old for the file's top-level `name:` only surfaces once
# `pull` / `up` runs, as a bare "(root) Additional property name is not allowed"
# (#1401). `config --quiet` validates the file and .env the same way `up` would,
# without contacting the Docker daemon. Must be called from the installation
# directory.
check_compose_supports_selfhost() {
  local version output

  if ! version="$(docker compose version 2>/dev/null)"; then
    fail "Docker Compose v2 is required, but 'docker compose' is not available.
  The legacy standalone 'docker-compose' (v1) is not supported.
  Install or update Docker Desktop, or on Linux the docker-compose-plugin package:
    https://docs.docker.com/compose/install/
  Then re-run the installer."
  fi

  if output="$(docker compose -f docker-compose.selfhost.yml config --quiet 2>&1)"; then
    return
  fi

  case "$output" in
    *"Additional property"*)
      fail "Your Docker Compose is too old for Multica's docker-compose.selfhost.yml.
  Found: ${version}
  Compose said: ${output}
  Update Docker Desktop, or on Linux the docker-compose-plugin package, to the latest release:
    https://docs.docker.com/compose/install/
  Then re-run the installer."
      ;;
    *)
      fail "Docker Compose could not load $INSTALL_DIR/docker-compose.selfhost.yml:
  ${output}
  Fix the problem above (for example a malformed line in $INSTALL_DIR/.env) and re-run the installer."
      ;;
  esac
}

# Fail before pulling and starting anything when a host port the stack needs is
# already taken, instead of letting Docker abort halfway through `up -d` with
# "port is already allocated" (#883). A port this installation's own running
# stack already publishes is not a conflict: re-running the installer to
# upgrade recreates those containers in place.
check_selfhost_ports() {
  local service container_port setting port
  for service in backend frontend; do
    case "$service" in
      backend)
        container_port=8080
        setting="PORT=<free port> in $INSTALL_DIR/.env (or BACKEND_PORT / API_PORT / SERVER_PORT if you already set one of those)"
        ;;
      frontend)
        container_port=3000
        setting="FRONTEND_PORT=<free port> in $INSTALL_DIR/.env"
        ;;
    esac

    port="$(compose_configured_port "$container_port")" || continue
    if [ "$(compose_published_port "$service" "$container_port" || true)" = "$port" ]; then
      continue
    fi

    if host_port_in_use "$port"; then
      fail "Port $port is already in use on this machine, so the Multica $service cannot be published on it.
  Stop whatever is listening there (see: lsof -nP -iTCP:$port -sTCP:LISTEN),
  or pick another port: set $setting
  and re-run the installer."
    fi
  done
}

detect_os() {
  case "$(uname -s)" in
    Darwin) OS="darwin" ;;
    Linux)  OS="linux" ;;
    MINGW*|MSYS*|CYGWIN*)
            fail "This script does not support Windows. Use the PowerShell installer instead:
  irm https://raw.githubusercontent.com/${REPO_SLUG}/${DEFAULT_BRANCH}/scripts/$(install_ps_script_name) | iex" ;;
    *)      fail "Unsupported operating system: $(uname -s). Multica supports macOS, Linux, and Windows." ;;
  esac

  ARCH="$(uname -m)"
  case "$ARCH" in
    x86_64)  ARCH="amd64" ;;
    aarch64) ARCH="arm64" ;;
    arm64)   ARCH="arm64" ;;
    *)       fail "Unsupported architecture: $ARCH" ;;
  esac
}

# ---------------------------------------------------------------------------
# CLI Installation
# ---------------------------------------------------------------------------
_dump_brew_log() {
  local log="$1"
  if [ -s "$log" ]; then
    warn "Homebrew output (last 80 lines):"
    tail -n 80 "$log" | sed 's/^/  /' >&2
  fi
}

install_cli_brew() {
  info "Installing Multica CLI via Homebrew..."
  local brew_log
  brew_log=$(mktemp)
  if ! brew tap multica-ai/tap >"$brew_log" 2>&1; then
    warn "Failed to add Homebrew tap. Falling back to GitHub Releases binary install."
    _dump_brew_log "$brew_log"
    rm -f "$brew_log"
    return 1
  fi
  # brew install exits non-zero if already installed on older Homebrew versions
  if ! brew install "$BREW_PACKAGE" >"$brew_log" 2>&1; then
    if brew list "$BREW_PACKAGE" >/dev/null 2>&1; then
      rm -f "$brew_log"
      ok "Multica CLI already installed via Homebrew"
    else
      warn "Failed to install multica via Homebrew. Falling back to GitHub Releases binary install."
      _dump_brew_log "$brew_log"
      rm -f "$brew_log"
      return 1
    fi
  else
    rm -f "$brew_log"
    ok "Multica CLI installed via Homebrew"
  fi
}

default_cli_bin_dir() {
  if [ -n "${MULTICA_BIN_DIR:-}" ]; then
    printf '%s' "$MULTICA_BIN_DIR"
    return
  fi

  if [ "$(uname -s)" = "Darwin" ]; then
    case "$(uname -m)" in
      arm64|aarch64)
        if [ -d /opt/homebrew/bin ] || [ -x /opt/homebrew/bin/brew ]; then
          printf '%s' '/opt/homebrew/bin'
          return
        fi
        ;;
    esac
    if [ -d /usr/local/bin ]; then
      printf '%s' '/usr/local/bin'
      return
    fi
    printf '%s' '/usr/local/bin'
    return
  fi

  if [ -d /usr/local/bin ]; then
    printf '%s' '/usr/local/bin'
    return
  fi

  printf '%s' "$HOME/.local/bin"
}

install_cli_binary() {
  info "Installing Multica CLI from GitHub Releases..."

  # Get latest release tag
  local latest
  latest=$(curl -sI "$REPO_WEB_URL/releases/latest" 2>/dev/null | grep -i '^location:' | sed 's/.*tag\///' | tr -d '\r\n' || true)
  if [ -z "$latest" ]; then
    warn "Could not determine latest release."
    return 1
  fi

  local version="${latest#v}"
  local url="https://github.com/${REPO_SLUG}/releases/download/${latest}/multica-cli-${version}-${OS}-${ARCH}.tar.gz"
  local tmp_dir
  tmp_dir=$(mktemp -d)

  info "Downloading $url ..."
  if ! curl -fsSL "$url" -o "$tmp_dir/multica.tar.gz"; then
    rm -rf "$tmp_dir"
    warn "Failed to download CLI binary."
    return 1
  fi

  if ! tar -xzf "$tmp_dir/multica.tar.gz" -C "$tmp_dir" multica; then
    rm -rf "$tmp_dir"
    warn "Failed to extract CLI binary from archive."
    return 1
  fi
  chmod +x "$tmp_dir/multica"

  if ! install_cli_to_bin_dir "$tmp_dir/multica"; then
    rm -rf "$tmp_dir"
    return 1
  fi

  rm -rf "$tmp_dir"
  return 0
}

install_cli_to_bin_dir() {
  local binary="$1"

  # `multica update` and the daemon's auto-update replace the binary in its own
  # directory, as the user running them. So a new install only goes to the
  # system directory when this user can write there, and never needs sudo
  # (#8110, #11417). An upgrade stays where the CLI already is, so the machine
  # does not end up with two copies.
  local bin_dir existing dest
  if [ -n "${MULTICA_BIN_DIR:-}" ]; then
    bin_dir="$MULTICA_BIN_DIR"
  elif existing="$(command -v multica)"; then
    bin_dir="$(dirname "$existing")"
  elif [ -w /usr/local/bin ]; then
    bin_dir="/usr/local/bin"
  else
    bin_dir="$HOME/.local/bin"
  fi

  mkdir -p "$bin_dir" 2>/dev/null || true
  if [ -w "$bin_dir" ]; then
    mv "$binary" "$bin_dir/multica"
  elif command_exists sudo; then
    info "$bin_dir is not writable by your user; installing with sudo..."
    if ! sudo mv "$binary" "$bin_dir/multica"; then
      fail "Could not write to $bin_dir. To install for your user only, run the installer with MULTICA_BIN_DIR=\"\$HOME/.local/bin\" set."
    fi
    warn "Automatic updates cannot replace the CLI in $bin_dir, because your user cannot write there. To fix this, see $UPDATE_PERMISSION_DOCS"
  else
    bin_dir="$HOME/.local/bin"
    mkdir -p "$bin_dir"
    mv "$binary" "$bin_dir/multica"
  fi

  dest="$bin_dir/multica"

  case ":$PATH:" in
    *":$bin_dir:"*) ;;
    *)
      export PATH="$bin_dir:$PATH"
      add_to_path "$bin_dir"
      PATH_STEP_DIR="$bin_dir"
      ;;
  esac

  if [ ! -x "$dest" ]; then
    fail "CLI binary missing or not executable at $dest"
  fi

  ok "Multica CLI installed to $dest"
}

install_cli_source() {
  info "Building Multica CLI from source..."

  local ref="${MULTICA_CLI_REF:-$DEFAULT_BRANCH}"
  if ! command_exists git; then
    warn "Git is not installed; cannot build from source."
    return 1
  fi
  if ! command_exists go; then
    warn "Go is not installed; cannot build from source."
    return 1
  fi

  local tmp_dir built src_dir
  tmp_dir=$(mktemp -d)
  src_dir="$tmp_dir/repo"
  built="$tmp_dir/multica"

  if ! git clone --depth 1 --branch "$ref" "$REPO_URL" "$src_dir" >"$tmp_dir/clone.log" 2>&1; then
    warn "Failed to clone $REPO_SLUG at ref $ref (see $tmp_dir/clone.log)."
    rm -rf "$tmp_dir"
    return 1
  fi

  if ! (cd "$src_dir/server" && go build -ldflags="-s -w" -o "$built" ./cmd/multica); then
    warn "Go build failed."
    rm -rf "$tmp_dir"
    return 1
  fi

  install_cli_to_bin_dir "$built"
  rm -rf "$tmp_dir"
  return 0
}

ensure_bin_dir_on_path() {
  local bin_dir="$1"
  if ! echo "$PATH" | tr ':' '\n' | grep -q "^$bin_dir$"; then
    export PATH="$bin_dir:$PATH"
    add_to_path "$bin_dir"
  fi
}

add_to_path() {
  local dir="$1"
  local line="export PATH=\"$dir:\$PATH\""
  for rc in "$HOME/.bashrc" "$HOME/.zshrc"; do
    # A new macOS account has no .zshrc yet, so create the login shell's file.
    if [ "${rc##*/}" = ".${SHELL##*/}rc" ]; then
      touch "$rc" 2>/dev/null || true
    fi
    if [ -f "$rc" ] && ! grep -qF "$dir" "$rc"; then
      # A read-only file must not fail the install; the summary prints the step.
      { printf '\n# Added by Multica installer\n%s\n' "$line" >> "$rc"; } 2>/dev/null || true
    fi
  done
}

# First "Next" step when the calling shell cannot find multica yet.
print_path_step() {
  if [ -n "$PATH_STEP_DIR" ]; then
    printf "     ${CYAN}export PATH=\"%s:\$PATH\"${RESET}   # This terminal cannot find multica yet\n" "$PATH_STEP_DIR"
  fi
}

get_latest_version() {
  # grep exits 1 when no match; use `|| true` to avoid triggering pipefail
  curl -sI "$REPO_WEB_URL/releases/latest" 2>/dev/null | grep -i '^location:' | sed 's/.*tag\///' | tr -d '\r\n' || true
}

get_selfhost_ref() {
  if [ -n "${MULTICA_SELFHOST_REF:-}" ]; then
    printf '%s' "$MULTICA_SELFHOST_REF"
    return
  fi

  local latest
  latest=$(get_latest_version)
  if [ -n "$latest" ]; then
    printf '%s' "$latest"
    return
  fi

  printf '%s' "main"
}

checkout_server_ref() {
  local ref="$1"
  local expected="" head=""

  # Fetch and checkout are best-effort: a missing remote or a shallow clone
  # should not abort here. The comparison below is what decides success.
  if [ "$ref" = "main" ]; then
    git fetch origin main --depth 1 2>/dev/null || true
    git checkout --force main 2>/dev/null || true
    git reset --hard origin/main 2>/dev/null || true
    expected=$(git rev-parse --verify --quiet 'origin/main^{commit}' 2>/dev/null || true)
  else
    git fetch origin --tags --force 2>/dev/null || true
    if git rev-parse --verify --quiet "refs/tags/$ref" >/dev/null; then
      git checkout --force "$ref" 2>/dev/null || git checkout --force "tags/$ref" 2>/dev/null || true
    else
      git fetch origin "$ref" --depth 1 2>/dev/null || true
      git checkout --force "$ref" 2>/dev/null || true
    fi
    expected=$(git rev-parse --verify --quiet "${ref}^{commit}" 2>/dev/null || true)
  fi

  head=$(git rev-parse --verify --quiet HEAD 2>/dev/null || true)
  if [ -z "$expected" ] || [ "$expected" != "$head" ]; then
    return 1
  fi
}

pull_official_selfhost_images() {
  if docker compose -f docker-compose.selfhost.yml pull; then
    return
  fi

  echo ""
  warn "Official images for the selected self-host channel are not published yet."
  echo "This can happen before the first GHCR release is available."
  echo "From $INSTALL_DIR, build from source instead:"
  echo "  docker compose -f docker-compose.selfhost.yml -f docker-compose.selfhost.build.yml up -d --build"
  exit 1
}

upgrade_cli_brew() {
  info "Upgrading Multica CLI via Homebrew..."
  brew update 2>/dev/null || true
  if brew upgrade "$BREW_PACKAGE" 2>/dev/null; then
    ok "Multica CLI upgraded via Homebrew"
  else
    # brew upgrade exits non-zero if already up to date
    ok "Multica CLI is already the latest version"
  fi
}

warn_homebrew_path_conflict() {
  if should_skip_brew && command_exists brew && brew list "$BREW_PACKAGE" >/dev/null 2>&1; then
    warn "Homebrew multica is still installed and may take precedence on PATH."
    warn "Consider: brew uninstall $BREW_PACKAGE"
  fi
}

install_cli() {
  if command_exists multica; then
    local current_ver
    # `multica version` outputs "multica 0.3.23 (commit: f46b929eb, built: 2026-06-16T10:11:56Z)" — extract just the version
    current_ver=$(multica version 2>/dev/null | awk 'NR==1{print $2}' || echo "unknown")

    local latest_ver
    latest_ver=$(get_latest_version)

    if [ -z "$latest_ver" ]; then
      # An empty lookup (offline, 500, no redirect) used to fall into the
      # "versions are equal" branch below and print "up to date". The installed
      # CLI still works, so keep it — but say what actually happened.
      warn "Could not determine the latest Multica CLI release; keeping the installed $current_ver. Check your network connection and re-run the installer to upgrade."
      return 0
    fi

    # Normalize: strip leading 'v' for comparison
    local current_cmp="${current_ver#v}"
    local latest_cmp="${latest_ver#v}"

    if [ "$current_cmp" = "$latest_cmp" ]; then
      ok "Multica CLI is up to date ($current_ver)"
      persist_fork_github_repo
      warn_homebrew_path_conflict
      return 0
    fi

    info "Multica CLI $current_ver installed, latest is $latest_ver — upgrading..."
    if ! should_skip_brew && command_exists brew && brew list "$BREW_PACKAGE" >/dev/null 2>&1; then
      upgrade_cli_brew
    elif ! install_cli_binary; then
      install_cli_source || fail "Failed to upgrade Multica CLI."
    fi

    local new_ver
    new_ver=$(multica version 2>/dev/null | awk 'NR==1{print $2}' || echo "unknown")
    ok "Multica CLI upgraded ($current_ver → $new_ver)"
    persist_fork_github_repo
    warn_homebrew_path_conflict
    return 0
  fi

  if should_skip_brew; then
    install_cli_binary || install_cli_source || fail "Failed to install Multica CLI."
  elif command_exists brew; then
    install_cli_brew || install_cli_binary || install_cli_source || fail "Failed to install Multica CLI."
  else
    install_cli_binary || install_cli_source || fail "Failed to install Multica CLI."
  fi

  # Verify
  if ! command_exists multica; then
    fail "CLI installed but 'multica' not found on PATH. You may need to restart your shell."
  fi
  persist_fork_github_repo
  warn_homebrew_path_conflict
}

# ---------------------------------------------------------------------------
# Docker check
# ---------------------------------------------------------------------------
check_docker() {
  if ! command_exists docker; then
    printf "\n"
    fail "Docker is not installed. Multica self-hosting requires Docker and Docker Compose.

Install Docker:
  macOS:  https://docs.docker.com/desktop/install/mac-install/
  Linux:  https://docs.docker.com/engine/install/

After installing Docker, re-run this script with --with-server."
  fi

  if ! docker info >/dev/null 2>&1; then
    fail "Docker is installed but not running. Please start Docker and re-run this script."
  fi

  ok "Docker is available"
}

# ---------------------------------------------------------------------------
# Server setup (self-host / --with-server)
# ---------------------------------------------------------------------------
setup_server() {
  info "Setting up Multica server..."
  local server_ref
  server_ref=$(get_selfhost_ref)
  info "Using self-host assets from ${server_ref}..."

  if [ -d "$INSTALL_DIR/.git" ]; then
    info "Updating existing installation at $INSTALL_DIR..."
    cd "$INSTALL_DIR"
  else
    info "Cloning Multica repository..."
    if ! command_exists git; then
      fail "Git is not installed. Please install git and re-run."
    fi
    # Remove leftover directory from a previously interrupted clone
    if [ -d "$INSTALL_DIR" ]; then
      warn "Removing incomplete installation at $INSTALL_DIR..."
      rm -rf "$INSTALL_DIR"
    fi
    mkdir -p "$(dirname "$INSTALL_DIR")"
    git clone --depth 1 "$REPO_URL" "$INSTALL_DIR"
    cd "$INSTALL_DIR"
  fi

  if ! checkout_server_ref "$server_ref"; then
    fail "Could not check out $server_ref at $INSTALL_DIR. Check your network connection and re-run the installer."
  fi

  ok "Repository ready at $INSTALL_DIR ($server_ref)"

  # Generate .env if needed
  if [ ! -f .env ]; then
    info "Creating .env with random secrets..."
    cp .env.example .env
    local jwt pgpass
    jwt=$(openssl rand -hex 32)
    pgpass=$(openssl rand -hex 24)
    if [ "$(uname -s)" = "Darwin" ]; then
      sed -i '' "s/^JWT_SECRET=.*/JWT_SECRET=$jwt/" .env
      sed -i '' "s/^POSTGRES_PASSWORD=.*/POSTGRES_PASSWORD=$pgpass/" .env
      sed -i '' -E "s#^(DATABASE_URL=postgres://[^:]+:)[^@]*(@.*)#\1$pgpass\2#" .env
    else
      sed -i "s/^JWT_SECRET=.*/JWT_SECRET=$jwt/" .env
      sed -i "s/^POSTGRES_PASSWORD=.*/POSTGRES_PASSWORD=$pgpass/" .env
      sed -i -E "s#^(DATABASE_URL=postgres://[^:]+:)[^@]*(@.*)#\1$pgpass\2#" .env
    fi
    ok "Generated .env with random JWT_SECRET and POSTGRES_PASSWORD"
  else
    ok "Using existing .env"
  fi

  patch_fork_selfhost_env .env
  check_compose_supports_selfhost
  check_selfhost_ports

  # Start Docker Compose
  info "Pulling official Multica images..."
  pull_official_selfhost_images
  info "Starting Multica services (this may take a few minutes on first run)..."
  docker compose -f docker-compose.selfhost.yml up -d

  # Read the ports Compose actually published, once, and reuse them for both the
  # health check and the summary so the two can never disagree.
  if ! SELFHOST_BACKEND_PORT="$(compose_published_port backend 8080)"; then
    fail "Started the stack but could not read the backend host port from Docker Compose.
  Check it with: cd $INSTALL_DIR && docker compose -f docker-compose.selfhost.yml ps"
  fi
  if ! SELFHOST_FRONTEND_PORT="$(compose_published_port frontend 3000)"; then
    fail "Started the stack but could not read the frontend host port from Docker Compose.
  Check it with: cd $INSTALL_DIR && docker compose -f docker-compose.selfhost.yml ps"
  fi

  # Wait for health check
  info "Waiting for backend to be ready..."
  SELFHOST_BACKEND_READY=false
  for i in $(seq 1 45); do
    if curl -sf "http://localhost:${SELFHOST_BACKEND_PORT}/health" >/dev/null 2>&1; then
      SELFHOST_BACKEND_READY=true
      break
    fi
    sleep 2
  done

  if [ "$SELFHOST_BACKEND_READY" = true ]; then
    ok "Multica server is running"
  else
    warn "Backend readiness was not confirmed. Check logs with:"
    echo "  cd $INSTALL_DIR && docker compose -f docker-compose.selfhost.yml logs"
    echo ""
  fi
}


# ---------------------------------------------------------------------------
# Main: Default mode (install / upgrade CLI only)
# ---------------------------------------------------------------------------
run_default() {
  printf "\n"
  printf "${BOLD}  Multica — Installer${RESET}\n"
  printf "\n"

  detect_os
  install_cli

  printf "\n"
  printf "${BOLD}${GREEN}━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━${RESET}\n"
  printf "${BOLD}${GREEN}  ✓ Multica CLI is ready!${RESET}\n"
  printf "${BOLD}${GREEN}━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━${RESET}\n"
  printf "\n"
  printf "  ${BOLD}Next: configure your environment${RESET}\n"
  printf "\n"
  print_path_step
  printf "     ${CYAN}multica setup${RESET}                # Connect to Multica Cloud (multica.ai)\n"
  printf "     ${CYAN}multica setup self-host${RESET}       # Connect to a self-hosted server\n"
  printf "\n"
  print_remote_server_token_hint
  printf "  ${BOLD}Self-hosting?${RESET} Install the server first:\n"
  printf "     curl -fsSL %s | bash -s -- --with-server\n" "$(install_script_url)"
  printf "\n"
}

# ---------------------------------------------------------------------------
# Main: With-server mode (provision self-host infrastructure + install CLI)
# ---------------------------------------------------------------------------
run_with_server() {
  printf "\n"
  printf "${BOLD}  Multica — Self-Host Installer${RESET}\n"
  printf "  Provisioning server infrastructure + installing CLI\n"
  printf "\n"

  detect_os
  check_docker
  setup_server
  install_cli

  printf "\n"
  if [ "$SELFHOST_BACKEND_READY" = true ]; then
    printf "${BOLD}${GREEN}━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━${RESET}\n"
    printf "${BOLD}${GREEN}  ✓ Multica server is running and CLI is ready!${RESET}\n"
    printf "${BOLD}${GREEN}━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━${RESET}\n"
  else
    printf "${BOLD}${YELLOW}━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━${RESET}\n"
    printf "${BOLD}${YELLOW}  ⚠ Multica CLI is ready, but the backend did not pass its health check.${RESET}\n"
    printf "${BOLD}${YELLOW}    Check the logs before connecting:${RESET}\n"
    printf "${BOLD}${YELLOW}    cd %s && docker compose -f docker-compose.selfhost.yml logs${RESET}\n" "$INSTALL_DIR"
    printf "${BOLD}${YELLOW}━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━${RESET}\n"
  fi
  printf "\n"
  printf "  ${BOLD}Frontend:${RESET}  http://localhost:%s\n" "$SELFHOST_FRONTEND_PORT"
  printf "  ${BOLD}Backend:${RESET}   http://localhost:%s\n" "$SELFHOST_BACKEND_PORT"
  printf "  ${BOLD}Server at:${RESET} %s\n" "$INSTALL_DIR"
  printf "\n"
  printf "  ${BOLD}Next: configure your CLI to connect${RESET}\n"
  printf "\n"
  print_path_step
  printf "     ${CYAN}multica setup self-host${RESET}   # Configure + authenticate + start daemon\n"
  printf "\n"
  printf "  ${BOLD}Login:${RESET} configure ${CYAN}RESEND_API_KEY${RESET} in .env for email codes,\n"
  printf "  or read the generated code from backend logs when Resend is unset.\n"
  printf "\n"
  printf "  ${BOLD}To stop all services:${RESET}\n"
  printf "     curl -fsSL %s | bash -s -- --stop\n" "$(install_script_url)"
  printf "\n"
}

# ---------------------------------------------------------------------------
# Stop: shut down a self-hosted installation
# ---------------------------------------------------------------------------
run_stop() {
  printf "\n"
  info "Stopping Multica services..."

  if [ -d "$INSTALL_DIR" ]; then
    cd "$INSTALL_DIR"
    if [ -f docker-compose.selfhost.yml ]; then
      docker compose -f docker-compose.selfhost.yml down
      ok "Docker services stopped"
    else
      warn "No docker-compose.selfhost.yml found at $INSTALL_DIR"
    fi
  else
    warn "No Multica installation found at $INSTALL_DIR"
  fi

  if command_exists multica; then
    multica daemon stop 2>/dev/null && ok "Daemon stopped" || true
  fi

  printf "\n"
}

# ---------------------------------------------------------------------------
# Entry point
# ---------------------------------------------------------------------------
main() {
  local mode="default"

  while [ $# -gt 0 ]; do
    case "$1" in
      --with-server) mode="with-server" ;;
      --local)       mode="with-server" ;;  # backwards compat alias
      --stop)        mode="stop" ;;
      --help|-h)
        echo "Usage: install.sh [--with-server | --stop]"
        echo ""
        echo "  (default)       Install / upgrade the Multica CLI"
        echo "  --with-server   Install CLI + provision a self-host server (Docker)"
        echo "  --stop          Stop a self-hosted installation"
        echo ""
        echo "Environment variables:"
        echo "  MULTICA_GITHUB_REPO   GitHub owner/repo slug for releases and source"
        echo "                        builds (default: multica-ai/multica)"
        echo "  MULTICA_GITHUB_BRANCH Branch for install-script URLs (default: main)"
        echo "  MULTICA_SKIP_BREW     Set to 1 to skip Homebrew install/upgrade"
        echo "  MULTICA_CLI_REF       Git ref to build the CLI from when no release"
        echo "                        binary is available (default: main)"
        echo "  MULTICA_INSTALL_DIR   Self-host server install directory"
        echo "                        (default: \$HOME/.multica/server)"
        echo "  MULTICA_BIN_DIR       Target directory for the CLI binary when"
        echo "                        installing from GitHub Releases (default: where"
        echo "                        multica is already installed, else /usr/local/bin"
        echo "                        if you can write to it, else \$HOME/.local/bin)"
        echo "  MULTICA_SELFHOST_REF  Git ref to check out for self-host assets"
        echo "                        (default: latest release tag, falling back to main)"
        echo ""
        echo "After installation, run 'multica setup' to configure your environment."
        exit 0
        ;;
      *) warn "Unknown option: $1" ;;
    esac
    shift
  done

  case "$mode" in
    default)     run_default ;;
    with-server) run_with_server ;;
    stop)        run_stop ;;
  esac
}

main "$@"
