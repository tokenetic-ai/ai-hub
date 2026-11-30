#!/usr/bin/env bash
# install.sh: install or upgrade AI Hub on this computer.
#
#   bash install.sh              install, or upgrade after `git pull`
#   bash install.sh --uninstall  stop AI Hub and remove it from startup (keeps
#                                your chats, accounts and config)
#
# macOS: a login item in your account (no sudo); it starts when you log in,
#        and the page opens when it's ready.
# Linux: a systemd service (asks for sudo) that runs as you and starts at boot.
#
# On the first start AI Hub writes its config for this machine and the page
# asks you to create the admin account.
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
SELF="$SCRIPT_DIR/$(basename "${BASH_SOURCE[0]}")"

# Set when re-run under sudo after building as the invoking user (Linux).
BUILT=0
if [ "${1:-}" = "--built" ]; then
    BUILT=1
    shift
fi
UNINSTALL=0
if [ "${1:-}" = "--uninstall" ]; then
    UNINSTALL=1
fi

# version_flags prints the -ldflags that stamp the newest release tag of this
# checkout (v0.2.0) into the build, so Settings → About and the update check
# know the version. Prints nothing outside a git checkout (a downloaded zip:
# on a Mac without the developer tools, git would pop up an installer) or
# before the first tag; the build then says "dev".
version_flags() {
    [ -e "$SCRIPT_DIR/.git" ] || return 0
    command -v git >/dev/null 2>&1 || return 0
    local tag
    tag=$(git -C "$SCRIPT_DIR" describe --tags --abbrev=0 --match 'v[0-9]*' 2>/dev/null) || return 0
    case "$tag" in
        v[0-9]*.[0-9]*.[0-9]*) printf '%s' "-X github.com/tokenetic-ai/ai-hub/internal/app.Version=$tag" ;;
    esac
}

# build makes ./ai-hub from the source; always when Go is there (incremental,
# so cheap), so re-running after `git pull` never installs a stale binary.
build() {
    if command -v go >/dev/null 2>&1; then
        echo "==> Building AI Hub..."
        local flags
        flags=$(version_flags)
        if [ "$(id -u)" -eq 0 ] && [ -n "${SUDO_USER:-}" ]; then
            # Build as the invoking user so the repo isn't left owned by root.
            sudo -u "$SUDO_USER" env "PATH=$PATH" bash -c 'cd "$1" && go build ${2:+-ldflags "$2"} -o ai-hub ./cmd/ai-hub' _ "$SCRIPT_DIR" "$flags"
        else
            (cd "$SCRIPT_DIR" && go build ${flags:+-ldflags "$flags"} -o ai-hub ./cmd/ai-hub)
        fi
    elif [ -f "$SCRIPT_DIR/ai-hub" ]; then
        echo "WARNING: Go isn't installed; installing the existing $SCRIPT_DIR/ai-hub, which may be out of date." >&2
    else
        echo "ERROR: Go isn't installed and there is no built ai-hub to install." >&2
        echo "       macOS: brew install go    Linux: https://go.dev/doc/install" >&2
        exit 1
    fi
}

# configured_port is manager_port from an existing config, else 8080.
configured_port() {
    local p=""
    [ -f "$1" ] && p="$(sed -n 's/^manager_port:[[:space:]]*\([0-9][0-9]*\).*/\1/p' "$1" | head -n 1)"
    echo "${p:-8080}"
}

# ---------------------------------------------------------------- macOS ---

install_mac() {
    local label="ai.tokenetic.ai-hub"
    # Where things go; overridable for testing.
    local app_dir="${APP_DIR:-$HOME/Library/Application Support/AI Hub}"
    local agents_dir="${AGENTS_DIR:-$HOME/Library/LaunchAgents}"
    local log_dir="${LOG_DIR:-$HOME/Library/Logs/AI Hub}"
    local wait_seconds="${WAIT_SECONDS:-30}"
    local plist="$agents_dir/$label.plist" log_file="$log_dir/ai-hub.log"

    if [ "$(id -u)" = 0 ]; then
        echo "ERROR: on a Mac, run this as yourself, without sudo: AI Hub runs in your account." >&2
        exit 1
    fi
    local domain="gui/$(id -u)"

    if [ "$UNINSTALL" = 1 ]; then
        launchctl bootout "$domain/$label" 2>/dev/null || true
        rm -f "$plist" "$app_dir/ai-hub"
        echo "AI Hub is stopped and no longer starts when you log in."
        echo "Your chats, accounts and config are still in: $app_dir"
        exit 0
    fi

    build
    echo "==> Installing to $app_dir..."
    mkdir -p "$app_dir" "$agents_dir" "$log_dir"
    install -m 755 "$SCRIPT_DIR/ai-hub" "$app_dir/ai-hub.new"
    mv -f "$app_dir/ai-hub.new" "$app_dir/ai-hub"

    # A login item gets a short PATH; Homebrew's folders go first so
    # llama-server is found.
    local run_path="/opt/homebrew/bin:/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin"
    if [ ! -f "$app_dir/config.yaml" ] && ! PATH="$run_path" command -v llama-server >/dev/null 2>&1; then
        echo "NOTE: llama-server isn't installed yet. Install it with: brew install llama.cpp"
        echo "      (AI Hub starts anyway; models run once llama-server is there.)"
    fi

    # Text for the plist: & < > must be escaped in XML.
    xml() { printf '%s' "$1" | sed -e 's/&/\&amp;/g' -e 's/</\&lt;/g' -e 's/>/\&gt;/g'; }

    echo "==> Adding AI Hub to your login items ($plist)..."
    cat > "$plist.new" <<EOF
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
    <key>Label</key>
    <string>$label</string>
    <key>ProgramArguments</key>
    <array>
        <string>$(xml "$app_dir/ai-hub")</string>
        <string>-config</string>
        <string>$(xml "$app_dir/config.yaml")</string>
    </array>
    <key>WorkingDirectory</key>
    <string>$(xml "$app_dir")</string>
    <key>EnvironmentVariables</key>
    <dict>
        <key>PATH</key>
        <string>$run_path</string>
    </dict>
    <key>RunAtLoad</key>
    <true/>
    <!-- Start again if it crashes; a normal stop (logout, uninstall) stays stopped. -->
    <key>KeepAlive</key>
    <dict>
        <key>SuccessfulExit</key>
        <false/>
    </dict>
    <key>ThrottleInterval</key>
    <integer>10</integer>
    <!-- Not a background job: macOS mustn't slow down replies. -->
    <key>ProcessType</key>
    <string>Interactive</string>
    <key>StandardOutPath</key>
    <string>$(xml "$log_file")</string>
    <key>StandardErrorPath</key>
    <string>$(xml "$log_file")</string>
</dict>
</plist>
EOF
    mv -f "$plist.new" "$plist"

    # Restart with the new binary: stop the running copy, if any, then load.
    launchctl bootout "$domain/$label" 2>/dev/null || true
    for _ in $(seq 1 20); do
        launchctl print "$domain/$label" >/dev/null 2>&1 || break
        sleep 0.5
    done
    launchctl enable "$domain/$label"
    launchctl bootstrap "$domain" "$plist"

    local url="http://localhost:$(configured_port "$app_dir/config.yaml")/" up=0
    echo "==> Waiting for AI Hub to answer..."
    for _ in $(seq 1 "$((wait_seconds * 2))"); do
        if curl -sf "${url}health" >/dev/null 2>&1; then
            up=1
            break
        fi
        sleep 0.5
    done

    echo
    if [ "$up" = 1 ]; then
        echo "Done. AI Hub runs at $url and starts when you log in."
        [ -z "${NO_OPEN:-}" ] && open "$url"
    else
        echo "AI Hub was installed but doesn't answer at $url yet."
        echo "Look at the log for why (another program on that port?):"
    fi
    echo "  First time: the page asks you to create the admin account."
    echo "  Log:        tail -f \"$log_file\""
    echo "  Settings:   \"$app_dir/config.yaml\" (most can be changed in the page)"
    echo "  Remove:     bash install.sh --uninstall"
    echo "  Tip: so the family can use it, keep the Mac awake: System Settings >"
    echo "       Battery (or Energy) > Prevent automatic sleeping when the display is off."
}

# ---------------------------------------------------------------- Linux ---

install_linux() {
    # Install locations; overridable for testing.
    local bin_dir="${BIN_DIR:-/usr/local/bin}"
    local conf_dir="${CONF_DIR:-/etc/ai-hub}"
    local unit_dir="${UNIT_DIR:-/etc/systemd/system}"

    if [ "$UNINSTALL" = 1 ]; then
        if [ "$(id -u)" -ne 0 ]; then
            echo "==> Re-running as root..."
            exec sudo bash "$SELF" "$@"
        fi
        systemctl disable --now ai-hub 2>/dev/null || true
        rm -f "$unit_dir/ai-hub.service" "$bin_dir/ai-hub"
        systemctl daemon-reload
        echo "AI Hub is stopped and no longer starts at boot."
        echo "Your chats, accounts and config are still in: $conf_dir"
        exit 0
    fi

    # The service runs as SERVICE_USER, else the user who invoked sudo.
    local user="${SERVICE_USER:-${SUDO_USER:-$(whoami)}}"
    if [ "$user" = "root" ]; then
        echo "ERROR: refusing to install the service as root: llama-server parses" >&2
        echo "downloaded model files and should not run with full privileges." >&2
        echo "Run this via sudo from your own account, or set SERVICE_USER=<user>." >&2
        exit 1
    fi
    if ! id "$user" >/dev/null 2>&1; then
        echo "ERROR: user '$user' does not exist on this system." >&2
        echo "Set SERVICE_USER to a valid account or run as that user." >&2
        exit 1
    fi
    local group
    group="$(id -gn "$user")"

    if [ "$BUILT" != 1 ]; then
        build
    fi
    if [ "$(id -u)" -ne 0 ]; then
        echo "==> Re-running as root..."
        exec sudo bash "$SELF" --built "$@"
    fi

    echo "==> Installing as user: $user (group: $group)"
    echo "==> Installing binary to $bin_dir/ai-hub..."
    # Write a new file and rename it into place: the running service keeps its
    # old inode, whereas cp over a running executable fails ("Text file busy")
    # or corrupts the live process.
    mkdir -p "$bin_dir"
    install -m 755 "$SCRIPT_DIR/ai-hub" "$bin_dir/ai-hub.new"
    mv -f "$bin_dir/ai-hub.new" "$bin_dir/ai-hub"

    # AI Hub writes config.yaml (on its first start) and chats.db here, as the
    # service user.
    local first=0
    [ -f "$conf_dir/config.yaml" ] || first=1
    echo "==> Creating $conf_dir/..."
    mkdir -p "$conf_dir"
    chown "$user:$group" "$conf_dir"

    echo "==> Installing systemd service..."
    mkdir -p "$unit_dir"
    # The unit carries LimitMEMLOCK=infinity: Keep models in RAM with "Pin
    # them" (ram_cache.lock) mlocks model files, which the default 8 MB limit
    # refuses.
    sed "s/^User=.*/User=$user/" "$SCRIPT_DIR/ai-hub.service" \
        | sed "s/^Group=.*/Group=$group/" \
        > "$unit_dir/ai-hub.service"
    chmod 644 "$unit_dir/ai-hub.service"
    systemctl daemon-reload
    systemctl enable ai-hub
    echo "==> Starting AI Hub..."
    systemctl restart ai-hub
    systemctl status ai-hub --no-pager || true

    local port host
    port="$(configured_port "$conf_dir/config.yaml")"
    host="$(hostname 2>/dev/null || echo localhost)"
    echo
    echo "Done. AI Hub runs at http://$host:$port/ and starts at boot."
    echo "  First time: open that page and create the admin account."
    echo "  Log:        journalctl -u ai-hub -f"
    echo "  Settings:   $conf_dir/config.yaml (most can be changed in the page)"
    echo "  Remove:     bash install.sh --uninstall"
    if [ "$first" = 1 ] && ! find_llama_server "$user"; then
        echo
        echo "NOTE: llama-server wasn't found, so no model can run yet. Get it either way:"
        echo "  - A release: download the build for your system and GPU from"
        echo "    https://github.com/ggml-org/llama.cpp/releases and unpack it in the"
        echo "    service user's home, so it's at ~/llama.cpp/build/bin/llama-server."
        echo "  - Build it: git clone https://github.com/ggml-org/llama.cpp && cd llama.cpp"
        echo "    cmake -B build -DGGML_CUDA=ON   (or -DGGML_VULKAN=ON, -DGGML_HIP=ON; none for CPU)"
        echo "    cmake --build build --config Release -j"
        echo "  Then pick it in Settings > System (with Advanced on), which lists the one it finds."
    fi
}

# find_llama_server is true when llama-server is on PATH or where AI Hub
# looks for it (programPlaces in internal/config/starter.go). LLAMA_PLACES
# replaces the list, for testing.
find_llama_server() {
    local home
    home="$(getent passwd "$1" 2>/dev/null | cut -d: -f6)"
    command -v llama-server >/dev/null 2>&1 && return 0
    local p
    for p in ${LLAMA_PLACES-/usr/local/bin/llama-server /usr/bin/llama-server $home/llama.cpp/build/bin/llama-server $home/workspace/llama.cpp/build/bin/llama-server /opt/llama.cpp/build/bin/llama-server}; do
        [ -x "$p" ] && return 0
    done
    return 1
}

case "$(uname -s)" in
Darwin) install_mac "$@" ;;
Linux) install_linux "$@" ;;
*)
    echo "ERROR: install.sh supports macOS and Linux. Elsewhere, build with" >&2
    echo "       go build -o ai-hub ./cmd/ai-hub and run ./ai-hub" >&2
    exit 1
    ;;
esac
