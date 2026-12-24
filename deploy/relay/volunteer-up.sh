#!/bin/sh
#
# One-line bring-up for a volunteer-run OpenRung relay on any Linux VPS:
#
#   curl -fsSL https://raw.githubusercontent.com/openrung/openrung/main/deploy/relay/volunteer-up.sh | sudo sh
#
# Runs the public relay image with the exact container posture of the
# Foundation fleet (the fleet tooling lives in openrung/ops): host networking,
# --cap-drop ALL --cap-add NET_BIND_SERVICE, read-only rootfs with a /tmp
# tmpfs, configuration in a root-owned mode-0600 /etc/openrung/relay.env —
# except that no OPENRUNG_FOUNDATION_TOKEN is installed, so the broker attests
# the relay volunteer-class.
#
# Re-running the same line is the update path: it preserves the old container
# until a separately named candidate registers and stays running, then promotes
# the candidate and removes the backup. A failed candidate automatically rolls
# back. The env file is preserved, so the stable relay identity
# (OPENRUNG_IDENTITY_SEED, minted once on first run) survives. To change other
# settings, edit /etc/openrung/relay.env and re-run.
#
# Overridable via env — pass through sudo, e.g. to name your relay:
#   curl -fsSL .../volunteer-up.sh | sudo env OPENRUNG_LABEL=my-relay sh
#   OPENRUNG_IMAGE        image to run (default ghcr.io/openrung/openrung-relay:stable)
#   OPENRUNG_BROKER_URL   broker to register with (default the broker's direct
#                         TLS origin — the CDN front challenges datacenter IPs)
#   OPENRUNG_PUBLIC_HOST  public IP/DNS clients use to reach this relay
#                         (skips auto-detection; required on the first run when
#                         detection is unavailable)
#   OPENRUNG_LABEL        relay name shown in the public relay directory
#                         (English letters, digits, Chinese characters,
#                         '.', '_', '-'; at most 63 characters, with each
#                         Chinese character counting as two — the relay's own
#                         label rules); when unset, the first run generates a
#                         random adjective-noun name in the fleet style. A re-run
#                         against an env file that has no name pins one the
#                         same way, so relays set up before naming existed
#                         stop changing their dashboard name on every restart.
#   OPENRUNG_OPERATOR_CONTACT
#                         contact email for this relay, sent privately to the
#                         broker so the project can reach you if the relay has
#                         an issue; never published in the relay directory.
#                         Optional. Set it (or set it empty to skip) to avoid
#                         the first-run question below.
#   OPENRUNG_REACHABILITY_WAIT
#                         seconds to keep checking whether the broker can
#                         reach this relay's port 443 after the relay is up
#                         (default 600 on a terminal, 0 when output is not a
#                         terminal, e.g. under cloud-init). 0 reports the
#                         verdict once and moves on.
#   OPENRUNG_TCP_TUNING   1 (default) applies the host TCP tuning described
#                         below; 0 leaves the host's TCP settings alone.
#                         Read on every run.
#   OPENRUNG_ACCESS_ADDRESS
#                         1 (default) gives the relay an IPv6 access address
#                         as described below; 0 leaves it without one and
#                         records that in relay.env. Read on every run until
#                         relay.env records an address or none.
#   OPENRUNG_NEW_DEST_RATE
#                         new destination addresses per second the host may
#                         open connections to (default 10; see the
#                         new-destination limit below); 'off' removes the
#                         limit. Read on every run.
#   OPENRUNG_DASHBOARD    1 (default) ends a run on a terminal by opening the
#                         relay's dashboard (see below); 0 only prints the
#                         command that opens it. Read on every run.
# Overrides configure the FIRST run; once /etc/openrung/relay.env exists it is
# authoritative and overrides are ignored (edit the file instead). The
# exceptions are the run-time knobs OPENRUNG_REACHABILITY_WAIT,
# OPENRUNG_TCP_TUNING, OPENRUNG_NEW_DEST_RATE and OPENRUNG_DASHBOARD, which no
# file records, so pass them on every run, and OPENRUNG_ACCESS_ADDRESS, read until relay.env
# records an address or none.
#
# Addresses: the relay's public address (OPENRUNG_PUBLIC_HOST, listed in the
# public relay directory) is the server's IPv4. On a server with a public
# IPv6 /64, the relay also gets an access address: one more IPv6 address from
# that /64, which the relay sends privately at registration and the broker
# hands only to enrolled IPv6 clients in place of the public address. The
# broker connects to the access address like the public one, and while it
# cannot (inbound TCP 443 over IPv6, ::/0, closed in the provider's firewall)
# those clients are handed the public address instead. The address is
# recorded as OPENRUNG_ACCESS_HOST in relay.env and kept on the interface by
# two systemd units (openrung-access-address.service and
# openrung-access-address-reassert.timer). A server whose provider does not
# route its /64 to it, or that runs without systemd, simply has none, and
# OPENRUNG_ACCESS_ADDRESS=0 records none on purpose. To
# remove it: systemctl disable --now openrung-access-address-reassert.timer
# openrung-access-address.service, delete both units' files (and the
# reassert .service) from /etc/systemd/system, set OPENRUNG_ACCESS_HOST= (empty)
# in relay.env, and re-run.
#
# TCP tuning: the relay shares the host's network stack, so the script switches
# the host to BBR congestion control and turns off the congestion-window reset
# after idle (net.ipv4.tcp_slow_start_after_idle = 0), the Foundation fleet's
# settings. This is host-wide: it applies to every TCP connection the server
# makes, not only the relay's. It persists in
# /etc/sysctl.d/90-openrung-tcp.conf, with tcp_bbr loaded at boot through
# /etc/modules-load.d/openrung-tcp.conf. A host already running a congestion
# control other than the kernel defaults (cubic, reno) is left as its operator
# configured it, and a kernel without BBR (some container-based VPSes) only
# gets a warning. To undo, delete those two files and reboot.
#
# New-destination limit: once the updated relay is verified and serving, the
# script loads the relay image's egress-limit nftables ruleset on the host, as
# the Foundation fleet does: the host may open connections to at most 10
# addresses per second that it has not contacted in the last 10 minutes
# (deploy/relay/egress-limit.sh has the details). Addresses in use are never
# limited, so browsing is unaffected; what it bounds is a client using the
# relay to scan, which is what draws abuse reports to a server's owner. Like
# the TCP tuning it is host-wide, but it lives in its own nftables table
# (inet openrung_egress) and leaves ufw, firewalld and any other ruleset
# alone. The script installs nftables on apt-based systems when missing,
# installs the image's script as /usr/local/sbin/openrung-egress-limit, and
# enables the boot unit it prints. OPENRUNG_NEW_DEST_RATE=off removes the
# limit. A failure only warns: the relay already serves.
#
# The one question: on a first run with a terminal attached, the script asks
# for an optional contact email (Enter skips; a suggestion found on the host,
# such as the sudo user's git email, is shown and only used when confirmed).
# Standard input is this script under curl|sh, so the question is asked on
# the terminal device. Without a terminal (cloud-init, pipes) or with
# OPENRUNG_OPERATOR_CONTACT set, nothing is asked; later runs never ask.
#
# Reachability: the relay listens on TCP 443, and the broker connects to that
# port from the internet before it accepts the registration; a closed port is
# refused with the reason, and the relay retries on its own until it opens.
# This script opens 443 in the host firewall it can see (ufw, firewalld), then
# reads the broker's answer from the relay log: accepted means serving; refused
# means the install is complete but blocked, so it prints the fix for the
# detected cloud provider and keeps checking while the volunteer opens the
# port. A provider firewall (security group, cloud firewall) lives outside the
# VM: nothing inside it can open that, so the answer is reported, never
# bypassed.
#
# Dashboard: the relay keeps its own status (state, address, time running,
# people helped, data carried, speed) and shows it as a live terminal screen
# with `relay -dashboard`. This script installs /usr/local/bin/openrung-relay,
# a two-line wrapper that opens that screen in the running container, and on
# a terminal ends the run inside it; q leaves the screen and the relay keeps
# running. The numbers never leave the server through it, and they start over
# when the relay restarts. A relay image without the dashboard (before 0.9.0)
# gets neither the command nor the screen.
#
# POSIX sh on purpose: this must run on whatever /bin/sh the volunteer's
# distro ships (dash, busybox ash, bash).
#
# Everything except helper definitions lives in main(), invoked on the last
# line: if the curl|sh stream is truncated mid-download, the shell hits EOF
# inside an unterminated function and parses nothing — a partial download can
# never execute a destructive prefix (like removing the serving container).
set -eu

# A private key (the identity seed) transits this script's variables: keep
# xtrace off even when a volunteer debugs with 'sudo sh -x', so the seed can
# never appear in trace output — same guard as the Foundation fleet tooling and the fleet
# bootstrap user-data.
{ set +x; } 2>/dev/null

die() { spinner_stop; echo "volunteer-up: error: $*" >&2; exit 1; }
log() { echo "volunteer-up: $*"; }

# Progress for the slow steps (installing packages, pulling the image, waiting
# on the broker): an animated line with the elapsed time below the step's log
# line, drawn only when stdout is a terminal so piped and cloud-init output
# stays plain text. The animation runs in the background and exits by itself
# once this script is gone, even when Ctrl-C reaches only the script.
SPINNER_PID=""
spinner_start() {
    [ -t 1 ] && [ -z "$SPINNER_PID" ] || return 0
    (
        trap - 0 HUP INT TERM
        sp_start=$(date +%s)
        sp_i=0
        while kill -0 "$$" 2>/dev/null; do
            case $((sp_i % 4)) in 0) sp_c='|' ;; 1) sp_c='/' ;; 2) sp_c='-' ;; *) sp_c='\' ;; esac
            printf '\r  %s %ss ' "$sp_c" "$(($(date +%s) - sp_start))"
            sp_i=$((sp_i + 1))
            sleep 0.25 2>/dev/null || sleep 1
        done
    ) &
    SPINNER_PID=$!
}
spinner_stop() {
    [ -n "$SPINNER_PID" ] || return 0
    kill "$SPINNER_PID" 2>/dev/null || :
    wait "$SPINNER_PID" 2>/dev/null || :
    SPINNER_PID=""
    printf '\r\033[K'
}

# Runs a slow, chatty command behind the progress line. Its output is kept
# out of the way and shown (the last 25 lines) only when it fails.
run_step() { # message command...
    rs_message=$1
    shift
    log "$rs_message"
    rs_out="$(mktemp 2>/dev/null)" || rs_out=""
    if [ -z "$rs_out" ]; then
        "$@"
        return
    fi
    spinner_start
    trap 'spinner_stop; rm -f "$rs_out"; exit 130' HUP INT TERM
    rs_status=0
    "$@" >"$rs_out" 2>&1 || rs_status=$?
    trap - HUP INT TERM
    spinner_stop
    if [ "$rs_status" -ne 0 ]; then tail -n 25 "$rs_out" >&2; fi
    rm -f "$rs_out"
    return "$rs_status"
}

# Default relay names: the same adjective-noun style the fleet provisioning
# helpers use, so volunteer relays show up
# in the dashboard alongside fleet names instead of as raw relay-ID hex. The
# label is published in the relay directory: a generated name is also the
# privacy-safe default — never derive one from the hostname or username.
#
# The vocabulary itself lives in the relay binary (internal/relayruntime/
# label_*.txt, compiled in via go:embed), so this script asks the image it has
# already pulled instead of carrying its own copy of the word lists. A second
# copy here would silently drift from the canonical one, which is exactly how
# the fleet ended up naming relays out of a 1,296-name space.
#
# Requires that the pull has already run — see the docker pull before the
# env-file branch below.
random_label() {
    # The image ENTRYPOINT builds its own argument list and discards anything
    # passed to `docker run`, so invoke the binary directly. It only prints a
    # name and exits: no network, no config, no privileged port.
    rl_label="$(docker run --rm --entrypoint /usr/local/bin/relay "$IMAGE" -print-label 2>/dev/null)" || rl_label=""
    rl_label="$(printf '%s' "$rl_label" | tr -d '\r\n')"
    if [ -n "$rl_label" ] && validate_label "$rl_label"; then
        printf '%s' "$rl_label"
        return 0
    fi
    # An image pinned via OPENRUNG_IMAGE may predate -print-label. Fall back to
    # random hex rather than reintroducing a word list: it needs no vocabulary
    # to stay in sync, and four random bytes collide far less often than an
    # adjective-noun pair does.
    printf 'relay-%s' "$(head -c 4 /dev/urandom | od -An -tx1 | tr -d ' \n')"
}

# Mirrors the ASCII part of the relay binary's own label rules
# (relay.NormalizeLabel, internal/relay/types.go): slug charset, at most 63
# characters. An ASCII-only label is decided here, where ${#...} counts
# characters exactly. In any other label only the ASCII bytes are checked (so no
# whitespace or control character passes); image_accepts_label asks the relay
# image about the rest. Enforcing the rules matters because the relay exits at
# startup on an invalid label: a bad value persisted into relay.env would
# crash-loop every later run until someone edits the file by hand.
validate_label() { # label
    # The trailing x keeps the command substitution from dropping a newline.
    vl_ascii="$(printf '%sx' "$1" | LC_ALL=C tr -d '\200-\377')"
    case "$vl_ascii" in *[!A-Za-z0-9._-]*) return 1 ;; esac
    [ "$vl_ascii" = "${1}x" ] || return 0
    [ "${#1}" -le 63 ]
}

# Whether the relay image, already pulled, starts with this name. Every image
# takes the ASCII names validate_label passes, so only another name is asked
# about: the image prints an accepted one back. An image that does not know such
# names prints a random one instead, and would crash-loop on this one.
image_accepts_label() { # label
    [ "$(printf '%s' "$1" | LC_ALL=C tr -d '\200-\377')" != "$1" ] || return 0
    ial_answer="$(docker run --rm --entrypoint /usr/local/bin/relay "$IMAGE" -print-label -label "$1" 2>/dev/null)" || return 1
    [ "$ial_answer" = "$1" ]
}

# Sets LABEL to the operator's OPENRUNG_LABEL, or to a generated name.
choose_label() {
    LABEL="${OPENRUNG_LABEL:-}"
    if [ -z "$LABEL" ]; then
        LABEL="$(random_label)"
        [ -n "$LABEL" ] || die "could not generate a relay name"
        return 0
    fi
    image_accepts_label "$LABEL" \
        || die "the relay image does not accept the name '$LABEL': $LABEL_RULES. Relay images from before Chinese names accept only the ASCII ones"
}

# Mirrors the broker's rule (relay.NormalizeOperatorContact,
# internal/relay/types.go): printable ASCII without spaces, at most 128
# characters, exactly one '@' after a non-empty local part, and a domain with a
# dot that neither starts nor ends it. A value the broker refuses would make the
# relay exit at startup, so it must never reach relay.env. Whitespace and
# control characters matter twice: the value lands in the env file, where a
# newline would inject a variable.
validate_contact() { # contact
    # The case pattern sees the whole value, embedded newlines included; the
    # grep below works line by line and cannot.
    case "$1" in '' | @* | *@*@* | *[![:graph:]]*) return 1 ;; esac
    # Byte-wise under the C locale: [:graph:] alone would admit non-ASCII
    # letters under bash in a UTF-8 locale.
    if printf '%s' "$1" | LC_ALL=C grep -q '[^!-~]'; then return 1; fi
    vc_domain=${1#*@}
    [ "$vc_domain" != "$1" ] || return 1
    case "$vc_domain" in .* | *.) return 1 ;; *.*) ;; *) return 1 ;; esac
    [ "${#1}" -le 128 ]
}

# A contact suggestion for the question: the git user.email of the user who
# ran sudo (or of root's own home when run as root). Only ever shown in the
# question and used when the operator confirms it — never stored silently.
suggest_contact() {
    command -v git >/dev/null 2>&1 || return 0
    if [ -n "${SUDO_USER:-}" ] && [ "$SUDO_USER" != root ]; then
        sc_home="$(awk -F: -v u="$SUDO_USER" '$1 == u { print $6; exit }' "$PASSWD_FILE" 2>/dev/null)" || sc_home=""
    else
        sc_home="${HOME:-}"
    fi
    [ -n "$sc_home" ] || return 0
    for sc_file in "$sc_home/.gitconfig" "$sc_home/.config/git/config"; do
        [ -f "$sc_file" ] || continue
        sc_email="$(git config --file "$sc_file" --get user.email 2>/dev/null)" || continue
        if validate_contact "$sc_email"; then
            printf '%s' "$sc_email"
            return 0
        fi
    done
}

# Ask for the optional operator contact on the terminal device and set
# OPERATOR_CONTACT to the answer (empty when skipped). Enter confirms a shown
# suggestion; a typed value replaces it; Enter without a suggestion, end of
# input, or three invalid answers skip. The caller only asks when a terminal
# can actually be opened.
#
# Call it directly, never inside $(...): the terminal read must happen in the
# script's own shell. Under curl|sudo sh, sudo runs the script in the
# background of its pseudo-terminal, so the first read stops it with SIGTTIN
# until sudo hands it the terminal; some sudo implementations then resume only
# the process they started, which would leave a reading subshell stopped and
# the install hung at the question.
ask_operator_contact() {
    ac_suggestion="$(suggest_contact)" || ac_suggestion=""
    ac_tries=0
    exec 3<"$TTY_DEVICE"
    while :; do
        ac_tries=$((ac_tries + 1))
        if [ -n "$ac_suggestion" ]; then
            printf '%s [%s]: ' "$CONTACT_QUESTION" "$ac_suggestion" >>"$TTY_DEVICE"
        else
            printf '%s: ' "$CONTACT_QUESTION" >>"$TTY_DEVICE"
        fi
        ac_answer=""
        if ! read -r ac_answer <&3; then
            printf '\n' >>"$TTY_DEVICE"
            ac_answer=""
            break
        fi
        if [ -z "$ac_answer" ]; then ac_answer="$ac_suggestion"; fi
        if [ -z "$ac_answer" ] || validate_contact "$ac_answer"; then break; fi
        if [ "$ac_tries" -ge 3 ]; then
            printf 'volunteer-up: skipping the contact; set OPENRUNG_OPERATOR_CONTACT in %s later if you want one\n' "$ENV_FILE" >>"$TTY_DEVICE"
            ac_answer=""
            break
        fi
        printf 'volunteer-up: that does not look like an email address (no spaces, at most 128 characters); press Enter to skip\n' >>"$TTY_DEVICE"
    done
    exec 3<&-
    OPERATOR_CONTACT=$ac_answer
}

# A terminal is attached when the terminal device opens; /dev/tty exists even
# without a controlling terminal, so test by opening it.
have_terminal() {
    (: <"$TTY_DEVICE" >>"$TTY_DEVICE") 2>/dev/null
}

# Strict dotted-quad, publicly-routable IPv4. The detection services' responses
# are untrusted input headed for the env file and the public relay directory: a
# glitched or truncated body must not register garbage, loopback, or private
# space as this relay's public address.
is_public_ipv4() {
    case "$1" in *[!0-9.]* | '' | .* | *. | *.*.*.*.* | *..*) return 1 ;; esac
    old_ifs=$IFS
    IFS=.
    # shellcheck disable=SC2086
    set -- $1
    IFS=$old_ifs
    [ "$#" -eq 4 ] || return 1
    for octet in "$@"; do
        # Reject leading zeros: some client IP parsers refuse (or read as
        # octal) addresses like 1.2.3.04, and no detection service emits them.
        case "$octet" in 0) ;; 0*) return 1 ;; esac
        [ "${#octet}" -le 3 ] || return 1
        [ "$octet" -le 255 ] || return 1
    done
    if [ "$1" -eq 0 ] || [ "$1" -eq 10 ] || [ "$1" -eq 127 ] || [ "$1" -ge 224 ]; then return 1; fi
    if [ "$1" -eq 100 ] && [ "$2" -ge 64 ] && [ "$2" -le 127 ]; then return 1; fi   # CGNAT
    if [ "$1" -eq 169 ] && [ "$2" -eq 254 ]; then return 1; fi
    if [ "$1" -eq 172 ] && [ "$2" -ge 16 ] && [ "$2" -le 31 ]; then return 1; fi
    # Special-purpose ranges that are not usable as a unique, globally
    # reachable VPS endpoint: IETF protocol assignments, TEST-NET-1/2/3,
    # deprecated 6to4 relay anycast, RFC1918, and benchmarking space.
    case "$1.$2.$3" in
        192.0.0 | 192.0.2 | 192.88.99 | 192.168.* \
            | 198.18.* | 198.19.* | 198.51.100 | 203.0.113) return 1 ;;
    esac
    return 0
}

detect_public_ipv4() {
    # The relay's public address is published in the relay directory anyway, so
    # a detection service learns nothing new. IPv4 on purpose: it matches the
    # rest of the fleet, and an IPv4 relay is reachable from v6-only clients
    # via their carrier's 464XLAT while the reverse is not true.
    #
    # Each attempt is captured and validated separately — a partial body from
    # a failed attempt must never concatenate with a later one. Command
    # substitution strips the trailing newline; is_public_ipv4 rejects any
    # other stray byte. busybox wget has no -4 flag, hence the plain-wget
    # retry; a dual-stack IPv6 answer from it fails validation harmlessly.
    for url in https://api.ipify.org https://checkip.amazonaws.com; do
        if command -v curl >/dev/null 2>&1; then
            ip="$(curl -fsS4 --max-time 10 "$url" 2>/dev/null)" || ip=""
        elif command -v wget >/dev/null 2>&1; then
            ip="$(wget -4 -q -T 10 -O - "$url" 2>/dev/null)" \
                || ip="$(wget -q -T 10 -O - "$url" 2>/dev/null)" \
                || ip=""
        else
            return 1
        fi
        if is_public_ipv4 "$ip"; then
            printf '%s' "$ip"
            return 0
        fi
    done
    return 1
}

container_inspect() {
    docker inspect --type container "$@"
}

container_exists() {
    container_inspect "$1" >/dev/null 2>&1
}

container_id() {
    container_inspect -f '{{.Id}}' "$1" 2>/dev/null
}

assert_volunteer_env() {
    if [ ! -e "$ENV_FILE" ] && [ ! -L "$ENV_FILE" ]; then return 0; fi
    [ -f "$ENV_FILE" ] || die "$ENV_FILE exists but is not a regular file"
    if grep -Eq '^OPENRUNG_FOUNDATION_TOKEN(=|[[:space:]]|$)' "$ENV_FILE"; then
        die "$ENV_FILE contains an OPENRUNG_FOUNDATION_TOKEN assignment; this host is Foundation-managed — use the Foundation fleet tooling"
    else
        grep_status=$?
        [ "$grep_status" -eq 1 ] || die "could not inspect $ENV_FILE for Foundation ownership"
    fi
}

container_foundation_marker() {
    container_inspect -f '{{range .Config.Env}}{{if eq (index (split . "=") 0) "OPENRUNG_FOUNDATION_TOKEN"}}present{{end}}{{end}}' \
        "$1" 2>/dev/null
}

# Best-effort rollback for a transaction that has already moved the previous
# relay aside. This function deliberately does not call die(): it runs from the
# exit trap, where recursive exits could strand the host in a worse state.
rollback_transaction() {
    set +e
    rollback_cleanup_ok=1

    if container_exists "$CONTAINER"; then
        rollback_current_id="$(container_id "$CONTAINER")"
        if [ -n "$OLD_ID" ] && [ "$rollback_current_id" = "$OLD_ID" ]; then
            rollback_running="$(container_inspect -f '{{.State.Running}}' "$CONTAINER" 2>/dev/null)"
            if [ "$rollback_running" != true ]; then docker start "$CONTAINER" >/dev/null; fi
            [ "$(container_inspect -f '{{.State.Running}}' "$CONTAINER" 2>/dev/null)" = true ]
            return
        fi
        # A signal can arrive after the verified candidate was renamed but
        # before the transaction flag was cleared. Never overwrite it.
        if [ -n "$CANDIDATE_ID" ] && [ "$rollback_current_id" = "$CANDIDATE_ID" ]; then
            return 0
        fi
        echo "volunteer-up: error: rollback found an unexpected '$CONTAINER' container; refusing to overwrite it" >&2
        return 1
    fi

    if [ -n "$CANDIDATE_ID" ] && container_exists "$CANDIDATE_ID"; then
        if [ "$(container_id "$CANDIDATE_ID")" != "$CANDIDATE_ID" ] \
            || ! docker rm -f "$CANDIDATE_ID" >/dev/null 2>&1; then
            rollback_cleanup_ok=0
        fi
    elif container_exists "$NEW_CONTAINER"; then
        echo "volunteer-up: error: rollback does not own '$NEW_CONTAINER'; refusing to remove that ambiguous container" >&2
        rollback_cleanup_ok=0
    fi

    if [ "$HAD_PREVIOUS" = 0 ]; then
        [ "$rollback_cleanup_ok" = 1 ]
        return
    fi
    container_exists "$OLD_CONTAINER" || {
        echo "volunteer-up: error: rollback could not find the previous '$OLD_CONTAINER' container" >&2
        return 1
    }
    rollback_old_id="$(container_id "$OLD_CONTAINER")"
    if [ -z "$OLD_ID" ] || [ "$rollback_old_id" != "$OLD_ID" ]; then
        echo "volunteer-up: error: rollback found that '$OLD_CONTAINER' changed identity; refusing to rename it" >&2
        return 1
    fi
    docker rename "$OLD_CONTAINER" "$CONTAINER" >/dev/null || return 1
    rollback_running="$(container_inspect -f '{{.State.Running}}' "$CONTAINER" 2>/dev/null)"
    if [ "$rollback_running" != true ]; then docker start "$CONTAINER" >/dev/null || return 1; fi
    if [ "$(container_inspect -f '{{.State.Running}}' "$CONTAINER" 2>/dev/null)" != true ]; then
        return 1
    fi
    log "restored the previous relay after the failed update"
    [ "$rollback_cleanup_ok" = 1 ]
    return
}

transaction_exit() {
    transaction_status=$1
    spinner_stop
    trap - 0 HUP INT TERM
    if [ "$TRANSACTION_ACTIVE" = 1 ]; then
        if ! rollback_transaction; then
            echo "volunteer-up: error: automatic rollback was incomplete; inspect '$CONTAINER', '$OLD_CONTAINER', and '$NEW_CONTAINER' before making changes" >&2
            transaction_status=1
        fi
    fi
    exit "$transaction_status"
}

# --- reachability ---------------------------------------------------------
# The relay serves on this port; it is the only port the script sets up.
RELAY_PORT=443

# Allows inbound TCP 443 in the host firewall when the host runs one of the
# two front-ends that own the whole ruleset: ufw (when active) or firewalld
# (when running). Both calls are idempotent. A hand-written nftables or
# iptables policy is left alone — inserting into somebody's ordered ruleset
# blind can break it — and is covered by the verdict below instead. Docker
# never opens this port: the container runs on the host network, which has
# no published-port rules. Never fatal; a failure here is reported and the
# broker's verdict says whether it mattered.
open_host_firewall() {
    if command -v ufw >/dev/null 2>&1; then
        ufw_state="$(ufw status 2>/dev/null | head -n 1)" || ufw_state=""
        case "$ufw_state" in
            "Status: active"*)
                if ufw allow "${RELAY_PORT}/tcp" >/dev/null 2>&1; then
                    log "host firewall: ufw allows ${RELAY_PORT}/tcp"
                else
                    log "warning: could not allow ${RELAY_PORT}/tcp in ufw; run: ufw allow ${RELAY_PORT}/tcp"
                fi
                ;;
        esac
    fi
    if command -v firewall-cmd >/dev/null 2>&1 \
        && [ "$(firewall-cmd --state 2>/dev/null)" = running ]; then
        # Runtime and permanent separately, rather than --reload, which would
        # drop runtime-only rules the operator added by hand.
        if firewall-cmd --add-port="${RELAY_PORT}/tcp" >/dev/null 2>&1 \
            && firewall-cmd --permanent --add-port="${RELAY_PORT}/tcp" >/dev/null 2>&1; then
            log "host firewall: firewalld allows ${RELAY_PORT}/tcp"
        else
            log "warning: could not allow ${RELAY_PORT}/tcp in firewalld; run: firewall-cmd --permanent --add-port=${RELAY_PORT}/tcp && firewall-cmd --reload"
        fi
    fi
}

# --- TCP tuning -------------------------------------------------------------
# Switches the host to BBR with no slow start after idle and persists both
# (see the header). Runs before the relay starts, so its connections use the
# new settings from the first one. Writes /proc directly: sysctl(8) is not on
# every minimal image, and these keys are plain files there. Never fatal; the
# relay serves either way.
tune_tcp() {
    if [ "$TCP_TUNING" = 0 ]; then
        log "TCP tuning: skipped (OPENRUNG_TCP_TUNING=0)"
        return 0
    fi
    tcp_current="$(cat "$PROC_NET_IPV4/tcp_congestion_control" 2>/dev/null)" || tcp_current=""
    case "$tcp_current" in
        cubic | reno | bbr) ;;
        '')
            log "warning: could not read the host's TCP congestion control; TCP tuning skipped"
            return 0
            ;;
        *)
            log "TCP tuning: leaving congestion control '$tcp_current' as this host's operator configured it"
            return 0
            ;;
    esac
    if ! grep -qw bbr "$PROC_NET_IPV4/tcp_available_congestion_control" 2>/dev/null; then
        modprobe tcp_bbr >/dev/null 2>&1 || :
    fi
    if ! grep -qw bbr "$PROC_NET_IPV4/tcp_available_congestion_control" 2>/dev/null; then
        log "warning: this kernel offers no BBR congestion control; the relay keeps '$tcp_current'"
        return 0
    fi
    if ! { printf 'bbr\n' >"$PROC_NET_IPV4/tcp_congestion_control" \
        && printf '0\n' >"$PROC_NET_IPV4/tcp_slow_start_after_idle"; } 2>/dev/null; then
        log "warning: could not change the host's TCP settings; the relay keeps '$tcp_current'"
        return 0
    fi
    if { mkdir -p "$SYSCTL_DIR" "$MODULES_LOAD_DIR" \
        && printf 'tcp_bbr\n' >"$MODULES_LOAD_DIR/openrung-tcp.conf" \
        && printf 'net.ipv4.tcp_congestion_control = bbr\nnet.ipv4.tcp_slow_start_after_idle = 0\n' \
            >"$SYSCTL_DIR/90-openrung-tcp.conf"; } 2>/dev/null; then
        log "TCP congestion control: bbr (persisted in $SYSCTL_DIR/90-openrung-tcp.conf; set OPENRUNG_TCP_TUNING=0 to skip)"
    else
        log "warning: TCP congestion control is bbr until the next reboot; could not persist it in $SYSCTL_DIR"
    fi
}

# --- IPv6 access address ----------------------------------------------------
# The access address is a random address in the /64 of the server's global
# IPv6 on its default-route interface, added deprecated (preferred_lft 0): the
# kernel accepts and answers connections to it but never picks it as the source
# of a new one, so the relay's own traffic (registration, heartbeats, client
# egress) stays on the primary addresses, and the relay checks exactly that
# before every registration. nodad skips duplicate address detection, which
# would hold the address tentative; 64 random bits make a collision negligible.
#
# Most VPS providers route the whole /64 to the server; some assign addresses
# one by one (AWS, Google Cloud, Azure, others), and an address they did not
# assign is unreachable. So before keeping it, the script proves the return
# path: one HTTPS request sent from that address to a large public DNS
# resolver's web front. When that fails, or anything else is missing, the
# address is removed again and the relay runs with its public address only.
# Never fatal. That proves routing, not that inbound TCP 443 is open: nothing
# here can test that from outside, so the broker does, and hands IPv6 clients
# the public address while the access address does not accept connections.
ACCESS_UNIT_NAME=openrung-access-address.service
ACCESS_REASSERT_NAME=openrung-access-address-reassert
ACCESS_PROBE_URLS="https://one.one.one.one https://dns.google"

# The last value of a key in the env file (docker --env-file: last wins).
env_value() { # key
    sed -n "s/^$1=//p" "$ENV_FILE" | tail -n 1
}

# Appends one KEY=value line to the env file, first ending a hand-edited last
# line that has no newline, so the two never run together into one setting.
append_env() { # line
    umask 077
    {
        cat "$ENV_FILE" \
            && if [ -n "$(tail -c 1 "$ENV_FILE")" ]; then printf '\n'; fi \
            && printf '%s\n' "$1"
    } >"$ENV_FILE.tmp" || die "could not stage ${1%%=*} into $ENV_FILE.tmp"
    mv "$ENV_FILE.tmp" "$ENV_FILE"
}

# Prints an IPv6 address as eight colon-separated groups, or fails on anything
# that is not a plain IPv6 address (embedded IPv4 included).
expand_ipv6() { # address
    printf '%s\n' "$1" | awk '
        NR > 1 || $0 == "" || /[^0-9A-Fa-f:]/ || /:::/ { bad = 1; exit }
        {
            halves = split($0, half, "::")
            if (halves > 2) { bad = 1; exit }
            nh = half[1] == "" ? 0 : split(half[1], h, ":")
            nt = (halves == 2 && half[2] != "") ? split(half[2], t, ":") : 0
            fill = 8 - nh - nt
            if ((halves == 1 && fill != 0) || (halves == 2 && fill < 1)) { bad = 1; exit }
            n = 0
            for (i = 1; i <= nh; i++) g[++n] = h[i]
            for (i = 1; i <= fill; i++) g[++n] = "0"
            for (i = 1; i <= nt; i++) g[++n] = t[i]
            out = ""
            for (i = 1; i <= 8; i++) {
                if (g[i] == "" || length(g[i]) > 4) { bad = 1; exit }
                out = out (i > 1 ? ":" : "") g[i]
            }
        }
        END { if (bad || out == "") exit 1; print out }'
}

# The first four groups of the interface's first stable /64 address in the
# public unicast space 2000::/3 (not deprecated, temporary or tentative).
# Linux reports unique local addresses (fc00::/7) as scope global too; the
# relay refuses those as an access address, so they are skipped here.
ipv6_prefix64() { # dev
    p6_addr="$(ip -6 -o address show dev "$1" scope global 2>/dev/null \
        | awk '/ (deprecated|tentative|temporary|dadfailed)( |$)/ { next }
               { a = tolower($4) }
               a ~ /^[23][0-9a-f][0-9a-f][0-9a-f]:.*\/64$/ { sub(/\/64$/, "", a); print a; exit }')" || return 1
    [ -n "$p6_addr" ] || return 1
    p6_full="$(expand_ipv6 "$p6_addr")" || return 1
    printf '%s' "$p6_full" | cut -d: -f1-4
}

# Succeeds when the address is on an interface and deprecated.
access_in_place() { # address
    ip -6 -o address show to "$1/128" 2>/dev/null | grep -q deprecated
}

# Succeeds when a request sent from the address gets any HTTP answer, which
# proves the provider routes the address back to this server.
access_routed() { # address
    for ar_url in $ACCESS_PROBE_URLS; do
        if curl -6 -s -o /dev/null --max-time 10 --interface "$1" "$ar_url" >/dev/null 2>&1; then
            return 0
        fi
    done
    return 1
}

access_address_unit() { # address dev
    cat <<UNIT
[Unit]
Description=OpenRung relay access address
After=network-online.target
Wants=network-online.target
Before=docker.service

[Service]
Type=oneshot
RemainAfterExit=yes
ExecStart=$IP_BIN -6 address replace $1/128 dev $2 preferred_lft 0 nodad
ExecStop=-$IP_BIN -6 address delete $1/128 dev $2

[Install]
WantedBy=multi-user.target
UNIT
}

# A network manager that reconfigures the interface (systemd-networkd restarted
# by unattended upgrades, for one) drops addresses it does not own, while the
# one-shot unit above stays "active". Every minute this re-adds the address
# when it is missing or no longer deprecated, logging a warning only then.
access_reassert_service() { # address dev
    cat <<UNIT
[Unit]
Description=Re-add the OpenRung relay access address if it is missing
After=${ACCESS_UNIT_NAME}

[Service]
Type=oneshot
LogLevelMax=notice
ExecCondition=$SYSTEMCTL_BIN is-active --quiet ${ACCESS_UNIT_NAME}
ExecStart=/bin/sh -c '$IP_BIN -6 -o address show to $1/128 | grep -q deprecated || { $IP_BIN -6 address replace $1/128 dev $2 preferred_lft 0 nodad && echo "<4>re-added access address $1 on $2"; }'
UNIT
}

access_reassert_timer() {
    cat <<UNIT
[Unit]
Description=Re-assert the OpenRung relay access address every minute

[Timer]
OnBootSec=1min
OnUnitActiveSec=1min
AccuracySec=5s

[Install]
WantedBy=timers.target
UNIT
}

# Writes and starts the boot unit and the re-assert timer for the address.
install_access_units() { # address dev
    (
        umask 022
        access_address_unit "$1" "$2" >"$SYSTEMD_UNIT_DIR/$ACCESS_UNIT_NAME" \
            && access_reassert_service "$1" "$2" >"$SYSTEMD_UNIT_DIR/$ACCESS_REASSERT_NAME.service" \
            && access_reassert_timer >"$SYSTEMD_UNIT_DIR/$ACCESS_REASSERT_NAME.timer"
    ) 2>/dev/null \
        && systemctl daemon-reload >/dev/null 2>&1 \
        && systemctl enable "$ACCESS_UNIT_NAME" >/dev/null 2>&1 \
        && systemctl restart "$ACCESS_UNIT_NAME" >/dev/null 2>&1 \
        && systemctl enable --now "$ACCESS_REASSERT_NAME.timer" >/dev/null 2>&1
}

# Undoes install_access_units and removes the address. Best effort.
remove_access_address() { # address dev
    systemctl disable --now "$ACCESS_REASSERT_NAME.timer" "$ACCESS_UNIT_NAME" >/dev/null 2>&1 || :
    rm -f "$SYSTEMD_UNIT_DIR/$ACCESS_UNIT_NAME" "$SYSTEMD_UNIT_DIR/$ACCESS_REASSERT_NAME.service" \
        "$SYSTEMD_UNIT_DIR/$ACCESS_REASSERT_NAME.timer"
    systemctl daemon-reload >/dev/null 2>&1 || :
    ip -6 address delete "$1/128" dev "$2" >/dev/null 2>&1 || :
}

access_none() { # reason
    log "IPv6 access address: none ($1); clients reach this relay at its public address"
}

# Gives the relay its access address unless the operator turned it off or
# relay.env already records one (or records none). Runs before the
# candidate is created, so the candidate's first registration carries it.
setup_access_address() {
    if grep -q '^OPENRUNG_ACCESS_HOST=' "$ENV_FILE"; then
        sa_addr="$(env_value OPENRUNG_ACCESS_HOST)"
        if [ -z "$sa_addr" ]; then
            log "IPv6 access address: none (OPENRUNG_ACCESS_HOST is empty in $ENV_FILE)"
        elif ip -o address show to "$sa_addr" 2>/dev/null | grep -q .; then
            log "IPv6 access address: $sa_addr"
        else
            log "warning: the access address $sa_addr in $ENV_FILE is not on this host, so the relay does not advertise it; to pick a new one, delete the OPENRUNG_ACCESS_HOST line from $ENV_FILE and re-run"
        fi
        return 0
    fi
    if [ "$ACCESS_ADDRESS" = 0 ]; then
        append_env "OPENRUNG_ACCESS_HOST="
        log "IPv6 access address: off (recorded as an empty OPENRUNG_ACCESS_HOST in $ENV_FILE; to add one, delete that line and re-run)"
        return 0
    fi
    # The relay refuses an access address outside direct mode, with
    # connection logging, or with a literal listen host, and would exit at
    # startup; leave hand-customised relays alone.
    if grep -Eq '^OPENRUNG_(MODE|TUNNEL|HUB_ADDR|WSS_FRONTS|CONNECTION_LOG)=.' "$ENV_FILE"; then
        access_none "$ENV_FILE sets a relay mode, tunnel, hub, WSS fronts or connection logging"
        return 0
    fi
    case "$(env_value OPENRUNG_LISTEN_HOST)" in
        '' | '::') ;;
        *) access_none "$ENV_FILE sets OPENRUNG_LISTEN_HOST"; return 0 ;;
    esac
    if [ ! -d "$SYSTEMD_RUN_DIR" ] || ! SYSTEMCTL_BIN="$(command -v systemctl)"; then
        access_none "keeping it across reboots needs systemd"
        return 0
    fi
    if ! IP_BIN="$(command -v ip)" || ! command -v curl >/dev/null 2>&1 || ! command -v od >/dev/null 2>&1; then
        access_none "needs the ip, curl and od commands"
        return 0
    fi
    sa_dev="$(ip -6 route show default 2>/dev/null | sed -n 's/.* dev \([^ ]*\).*/\1/p' | head -n 1)" || sa_dev=""
    case "$sa_dev" in
        '') access_none "no IPv6 default route"; return 0 ;;
        *[!A-Za-z0-9._@-]*) access_none "unexpected interface name"; return 0 ;;
    esac
    if ! sa_prefix="$(ipv6_prefix64 "$sa_dev")"; then
        access_none "no global IPv6 /64 on $sa_dev"
        return 0
    fi
    sa_iid="$(od -An -tx2 -N8 /dev/urandom | awk 'NF == 4 { print $1 ":" $2 ":" $3 ":" $4 }')" || sa_iid=""
    [ -n "$sa_iid" ] || { access_none "could not draw a random address"; return 0; }
    sa_addr="$sa_prefix:$sa_iid"
    if ! ip -6 address add "$sa_addr/128" dev "$sa_dev" preferred_lft 0 nodad >/dev/null 2>&1; then
        access_none "could not add an address on $sa_dev"
        return 0
    fi
    if ! access_in_place "$sa_addr"; then
        remove_access_address "$sa_addr" "$sa_dev"
        access_none "the kernel did not mark the address deprecated"
        return 0
    fi
    if ! access_routed "$sa_addr"; then
        remove_access_address "$sa_addr" "$sa_dev"
        access_none "the provider does not route other addresses of this server's /64 to it"
        return 0
    fi
    if ! install_access_units "$sa_addr" "$sa_dev" || ! access_in_place "$sa_addr"; then
        remove_access_address "$sa_addr" "$sa_dev"
        log "warning: could not install the systemd units that keep the IPv6 access address; the relay runs with its public address only"
        return 0
    fi
    append_env "OPENRUNG_ACCESS_HOST=$sa_addr"
    log "IPv6 access address: $sa_addr on $sa_dev (sent privately to the broker; never published; kept by $ACCESS_UNIT_NAME)"
    log "note: IPv6 clients use the access address only while inbound TCP 443 over IPv6 (::/0) is open in the provider's firewall; the broker checks, and hands them the public address otherwise"
}

# --- new-destination limit ---------------------------------------------------
# The image ships the ruleset script as /usr/local/bin/egress-limit, so it
# versions with the relay. As on the Foundation fleet, a capability-less,
# network-less container only copies it out; the host installs it at
# EGRESS_LIMIT_BIN and runs it with its own nft, which keeps userspace and
# kernel in step, then installs the boot unit the same script prints. Runs
# after the verified candidate is promoted, so the rules come from the image
# now serving and a rolled-back update leaves the host as it was. Never fatal.
apply_egress_limit() {
    if ! nft --version >/dev/null 2>&1; then
        if [ "$NEW_DEST_RATE" = off ]; then
            log "new-destination limit: off"
            return 0
        fi
        # Same installer as Docker above; on other distros nftables is the
        # volunteer's step, reported below.
        if command -v apt-get >/dev/null 2>&1; then
            log "installing nftables"
            spinner_start
            { apt-get -o DPkg::Lock::Timeout=300 update \
                && apt-get -o DPkg::Lock::Timeout=300 install -y nftables; } </dev/null >/dev/null 2>&1 || :
            spinner_stop
        fi
        if ! nft --version >/dev/null 2>&1; then
            log "warning: nftables is not installed, so the new-destination limit was not loaded; install nftables and re-run"
            return 0
        fi
    fi
    el_script="$(docker run --rm --network none --cap-drop ALL --entrypoint cat "$IMAGE" /usr/local/bin/egress-limit 2>/dev/null)" || el_script=""
    case "$el_script" in
        '#!/bin/sh'*) ;;
        *)
            log "warning: $IMAGE carries no egress-limit script; the new-destination limit was not loaded"
            return 0
            ;;
    esac
    if ! { mkdir -p "${EGRESS_LIMIT_BIN%/*}" \
        && printf '%s\n' "$el_script" >"$EGRESS_LIMIT_BIN.new" \
        && chmod 0755 "$EGRESS_LIMIT_BIN.new" \
        && mv "$EGRESS_LIMIT_BIN.new" "$EGRESS_LIMIT_BIN" \
        && "$EGRESS_LIMIT_BIN" apply "$NEW_DEST_RATE" >/dev/null; }; then
        rm -f "$EGRESS_LIMIT_BIN.new"
        log "warning: the new-destination limit could not be loaded; re-run to retry"
        return 0
    fi
    if [ "$NEW_DEST_RATE" = off ]; then
        log "new-destination limit: off (removed)"
        return 0
    fi
    # The saved ruleset survives a reboot only through the boot unit, and only
    # a host booted with systemd runs one.
    if [ -d "$SYSTEMD_RUN_DIR" ] \
        && "$EGRESS_LIMIT_BIN" unit >"$EGRESS_LIMIT_UNIT.new" \
        && chmod 0644 "$EGRESS_LIMIT_UNIT.new" \
        && mv "$EGRESS_LIMIT_UNIT.new" "$EGRESS_LIMIT_UNIT" \
        && systemctl daemon-reload >/dev/null 2>&1 \
        && systemctl enable "${EGRESS_LIMIT_UNIT##*/}" >/dev/null 2>&1; then
        log "new-destination limit: ${NEW_DEST_RATE}/s (OPENRUNG_NEW_DEST_RATE=off removes it)"
    else
        rm -f "$EGRESS_LIMIT_UNIT.new"
        log "warning: new-destination limit: ${NEW_DEST_RATE}/s until the next reboot; its boot unit could not be installed (re-run after a reboot to reload it)"
    fi
}

# Prints a provider token (aws, hetzner, gcp, azure, oracle, digitalocean,
# vultr, alibaba, tencent) from the DMI tables the hypervisor fills, or
# nothing when unknown. DMI needs no network and no metadata-service
# credentials; it only decides which instructions to print.
detect_provider() {
    dp_vendor="$(cat "$DMI_DIR/sys_vendor" 2>/dev/null)" || dp_vendor=""
    dp_product="$(cat "$DMI_DIR/product_name" 2>/dev/null)" || dp_product=""
    dp_asset="$(cat "$DMI_DIR/chassis_asset_tag" 2>/dev/null)" || dp_asset=""
    dp_bios="$(cat "$DMI_DIR/bios_version" 2>/dev/null)" || dp_bios=""
    case "$dp_asset" in
        OracleCloud.com) echo oracle; return 0 ;;
        7783-7084-3265-9085-8269-3286-77) echo azure; return 0 ;;
    esac
    case "$dp_vendor $dp_product $dp_bios" in
        "Amazon EC2"* | *amazon* | *"HVM domU"*) echo aws ;;
        Hetzner*) echo hetzner ;;
        Google*) echo gcp ;;
        DigitalOcean*) echo digitalocean ;;
        Vultr*) echo vultr ;;
        "Alibaba Cloud"*) echo alibaba ;;
        "Tencent Cloud"*) echo tencent ;;
        *) ;;
    esac
}

# Prints, for the detected provider, where the firewall outside the VM is
# opened. Every hint names the console path and the CLI equivalent; the
# generic fallback covers providers DMI does not identify.
provider_firewall_hint() { # provider
    case "$1" in
        aws)
            echo "  AWS: allow inbound TCP ${RELAY_PORT} from 0.0.0.0/0 AND ::/0."
            echo "    EC2: Security Groups -> the instance's group -> Inbound rules -> Add rule."
            echo "         aws ec2 authorize-security-group-ingress --group-id <sg-id> --protocol tcp --port ${RELAY_PORT} --cidr 0.0.0.0/0"
            echo "    Lightsail: the instance -> Networking -> IPv4 firewall -> Add rule (TCP ${RELAY_PORT}); repeat under IPv6."
            echo "         aws lightsail open-instance-public-ports --instance-name <name> --port-info fromPort=${RELAY_PORT},toPort=${RELAY_PORT},protocol=tcp"
            ;;
        hetzner)
            echo "  Hetzner Cloud: Firewalls -> the firewall attached to this server -> Inbound -> add TCP ${RELAY_PORT} from 0.0.0.0/0 and ::/0."
            echo "    hcloud firewall add-rule <firewall> --direction in --protocol tcp --port ${RELAY_PORT} --source-ips 0.0.0.0/0 --source-ips ::/0"
            ;;
        gcp)
            echo "  Google Cloud: VPC network -> Firewall -> Create rule: ingress, all instances (or this one's tag), TCP ${RELAY_PORT} from 0.0.0.0/0."
            echo "    gcloud compute firewall-rules create openrung-relay --direction INGRESS --allow tcp:${RELAY_PORT} --source-ranges 0.0.0.0/0"
            ;;
        azure)
            echo "  Azure: the VM -> Networking -> Network security group -> Inbound security rules -> Add: TCP ${RELAY_PORT}, Allow."
            echo "    az network nsg rule create -g <resource-group> --nsg-name <nsg> -n openrung-relay --priority 1000 --protocol Tcp --destination-port-ranges ${RELAY_PORT} --access Allow"
            ;;
        oracle)
            echo "  Oracle Cloud: Networking -> the VCN -> Security Lists (or the NSG) -> Ingress rule: TCP ${RELAY_PORT} from 0.0.0.0/0."
            echo "  Oracle images also ship an iptables REJECT rule inside the VM:"
            echo "    iptables -I INPUT 6 -p tcp --dport ${RELAY_PORT} -j ACCEPT && netfilter-persistent save"
            ;;
        digitalocean)
            echo "  DigitalOcean: Networking -> Firewalls -> the firewall on this Droplet -> Inbound Rules -> add TCP ${RELAY_PORT}."
            echo "    doctl compute firewall add-rules <firewall-id> --inbound-rules 'protocol:tcp,ports:${RELAY_PORT},address:0.0.0.0/0,address:::/0'"
            ;;
        vultr)
            echo "  Vultr: Products -> Firewall -> the group linked to this instance -> add inbound TCP ${RELAY_PORT} (or unlink the group)."
            ;;
        alibaba)
            echo "  Alibaba Cloud: ECS -> Security Groups -> the instance's group -> Inbound -> Add rule: TCP ${RELAY_PORT} from 0.0.0.0/0."
            ;;
        tencent)
            echo "  Tencent Cloud: CVM -> Security Groups -> the instance's group -> Inbound rules -> add TCP ${RELAY_PORT} from 0.0.0.0/0."
            ;;
        *)
            echo "  Your provider's console: the VM's firewall / security group -> inbound rule allowing TCP ${RELAY_PORT} from anywhere (0.0.0.0/0 and ::/0)."
            ;;
    esac
}

# The broker's latest answer from the relay log: 'reachable' once the broker
# accepted a registration ("registered relay"; it connects to the port before
# accepting), 'unreachable' while it refuses one ("public endpoint
# unreachable", the refusal the relay logs verbatim), empty before either.
# Newest line wins, so a refusal followed by a registration is reachable. Both
# phrases are deployment contracts: cmd/relay/main.go for the first,
# internal/broker/reachability.go for the second.
reachability_verdict() { # container
    rv_last="$(docker logs "$1" 2>&1 | grep -oE 'public endpoint unreachable|registered relay' | tail -n 1)"
    case "$rv_last" in
        'registered relay') echo reachable ;;
        'public endpoint unreachable') echo unreachable ;;
    esac
}

# Prints the operator's private usage page link, when the relay logged one:
# the broker hands it out at registration and the relay writes it to its log
# as "usage page: <link>". The page shows whether the broker can reach the
# relay and what the relay counted since it last started. The link carries the
# page's access token, so it is printed here and nowhere else; only an https
# link made of URL-safe characters is echoed, never arbitrary log content.
report_usage_page() { # container
    ru_link="$(docker logs "$1" 2>&1 \
        | sed -n 's|^usage page: \(https://[A-Za-z0-9._~:/-]*\)$|\1|p' | tail -n 1)" || ru_link=""
    [ -n "$ru_link" ] || return 0
    log "  usage:   $ru_link"
    log "           your relay's private page: people helped and data carried since it last started (anyone with the link can open it)"
}

# Whether the running relay image has the dashboard: images before 0.9.0 do
# not, and the image tag a host runs is the operator's choice.
dashboard_supported() { # container
    docker exec "$1" relay -help 2>&1 | grep -q -e '^  -dashboard'
}

# Installs the host command that opens the dashboard. The wrapper asks docker
# for a terminal only when it has one, so `openrung-relay | cat` and cron
# still get the numbers printed once. A failure only warns: the relay already
# serves, and the docker command the wrapper runs works without it.
install_dashboard_command() {
    if { mkdir -p "${DASHBOARD_BIN%/*}" \
        && printf '%s\n' '#!/bin/sh' \
            "# $DASHBOARD_MARKER: shows the OpenRung relay's dashboard." \
            "if [ -t 0 ] && [ -t 1 ]; then exec docker exec -it $CONTAINER relay -dashboard; fi" \
            "exec docker exec $CONTAINER relay -dashboard" >"$DASHBOARD_BIN.new" \
        && chmod 0755 "$DASHBOARD_BIN.new" \
        && mv "$DASHBOARD_BIN.new" "$DASHBOARD_BIN"; }; then
        return 0
    fi
    rm -f "$DASHBOARD_BIN.new"
    log "warning: could not install $DASHBOARD_BIN; open the dashboard with: docker exec -it $CONTAINER relay -dashboard"
    return 1
}

# Removes a wrapper this script installed earlier, when the relay now running
# has no dashboard for it to open. A file that is not ours is left alone.
remove_dashboard_command() {
    if grep -qF "$DASHBOARD_MARKER" "$DASHBOARD_BIN" 2>/dev/null; then
        rm -f "$DASHBOARD_BIN"
    fi
}

# Ends the run inside the dashboard. Standard input is this script under
# curl|sh, so the screen reads its keys from the terminal device. It replaces
# this shell rather than running under it, for the reason ask_operator_contact
# reads in the main shell: the terminal must be taken by the process sudo
# started. Call it last, with nothing left to do and no trap pending.
open_dashboard() { # container
    exec docker exec -it "$1" relay -dashboard <"$TTY_DEVICE"
}

# Reports whether the broker accepted the relay and, while the port is closed,
# prints the provider's fix and keeps re-reading the answer for up to
# REACHABILITY_WAIT seconds: the relay re-registers on its own (rounds of
# attempts backed off to a minute apart) and the broker probes the port each
# time, so a port opened in another window turns the answer within about a
# minute. The relay stays installed
# either way — it registers by itself once the port opens — so this never
# fails the run.
report_reachability() { # container
    rr_container=$1
    rr_verdict="$(reachability_verdict "$rr_container")"
    case "$rr_verdict" in
        reachable)
            log "done — this host is now serving as a volunteer-class OpenRung relay (the broker connected to its public port ${RELAY_PORT} before accepting it)"
            return 0
            ;;
        '')
            log "note: the relay has neither been accepted nor refused by the broker yet; check later with: docker logs $CONTAINER 2>&1 | grep -E 'registered relay|public endpoint'"
            return 0
            ;;
    esac
    rr_provider="$(detect_provider)"
    echo "volunteer-up: WARNING: the broker could not connect to this relay on TCP ${RELAY_PORT} and refused its registration, so no client is being handed it yet." >&2
    echo "volunteer-up: the relay itself is installed and running, retrying by itself; something outside it blocks the port. Open it here:" >&2
    provider_firewall_hint "$rr_provider" >&2
    echo "volunteer-up: (host firewalls: ufw and firewalld were handled by this script; a hand-written nftables/iptables policy needs its own accept rule for TCP ${RELAY_PORT})" >&2
    if [ "$REACHABILITY_WAIT" -le 0 ]; then
        echo "volunteer-up: the relay registers by itself once the port opens; check with: docker logs $CONTAINER 2>&1 | grep -E 'registered relay|public endpoint'" >&2
        return 0
    fi
    log "waiting up to ${REACHABILITY_WAIT}s for the port to open (Ctrl-C stops waiting; the relay keeps running)"
    rr_waited=0
    spinner_start
    trap 'spinner_stop; exit 130' HUP INT TERM
    while [ "$rr_waited" -lt "$REACHABILITY_WAIT" ]; do
        sleep 5
        rr_waited=$((rr_waited + 5))
        if [ "$(reachability_verdict "$rr_container")" = reachable ]; then
            trap - HUP INT TERM
            spinner_stop
            log "done — the broker accepted this relay now: this host is serving as a volunteer-class OpenRung relay"
            return 0
        fi
        # The progress line already shows the time waited on a terminal.
        if [ -z "$SPINNER_PID" ] && [ $((rr_waited % 60)) -eq 0 ]; then
            log "still unreachable after ${rr_waited}s; waiting for inbound TCP ${RELAY_PORT} to open"
        fi
    done
    trap - HUP INT TERM
    spinner_stop
    echo "volunteer-up: WARNING: still unreachable after ${REACHABILITY_WAIT}s. The relay keeps retrying and registers by itself once the port opens; check with: docker logs $CONTAINER 2>&1 | grep -E 'registered relay|public endpoint'" >&2
    return 0
}

# Returns 0 once the candidate has registered, 2 when it is running but the
# broker refused its registration because the port is unreachable (the
# candidate is healthy — the relay keeps retrying by itself — so an update
# must still promote it rather than roll back to a version with the same
# closed port), 1 when it stopped, restarted or did neither within 120s. The
# window covers the relay's three startup registration attempts (each a
# bounded broker probe, seconds apart) before it logs a refusal.
verify_candidate() {
    verify_container=$1
    log "waiting for the relay candidate to register with the broker"
    spinner_start
    verify_i=0
    while :; do
        verify_state="$(container_inspect -f '{{.State.Running}} {{.RestartCount}}' "$verify_container" 2>/dev/null)" \
            || verify_state=""
        verify_logs="$(docker logs "$verify_container" 2>&1)" || verify_logs=""
        if [ "$verify_state" = "true 0" ] \
            && printf '%s\n' "$verify_logs" | grep -q 'registered relay'; then
            spinner_stop
            log "$(printf '%s\n' "$verify_logs" | grep 'registered relay' | tail -1)"
            return 0
        fi
        if [ "$verify_state" = "true 0" ] \
            && printf '%s\n' "$verify_logs" | grep -q 'public endpoint unreachable'; then
            spinner_stop
            log "the relay candidate is running; the broker refused its registration because its public port is unreachable"
            return 2
        fi

        case "$verify_state" in
            true\ 0) ;;
            *)
                spinner_stop
                echo "volunteer-up: error: the relay candidate stopped or restarted (state: ${verify_state:-unavailable}); recent logs:" >&2
                docker logs --tail 25 "$verify_container" >&2 || true
                return 1
                ;;
        esac

        verify_i=$((verify_i + 1))
        if [ "$verify_i" -ge 60 ]; then
            spinner_stop
            echo "volunteer-up: error: the relay candidate did not register within 120s; recent logs:" >&2
            docker logs --tail 25 "$verify_container" >&2 || true
            return 1
        fi
        sleep 2
    done
}

main() {
    IMAGE="${OPENRUNG_IMAGE:-ghcr.io/openrung/openrung-relay:stable}"
    BROKER_URL="${OPENRUNG_BROKER_URL:-https://broker-origin.openrung.org}"
    ENV_FILE=/etc/openrung/relay.env
    DMI_DIR=/sys/class/dmi/id
    TTY_DEVICE=/dev/tty
    PASSWD_FILE=/etc/passwd
    PROC_NET_IPV4=/proc/sys/net/ipv4
    SYSCTL_DIR=/etc/sysctl.d
    MODULES_LOAD_DIR=/etc/modules-load.d
    EGRESS_LIMIT_BIN=/usr/local/sbin/openrung-egress-limit
    EGRESS_LIMIT_UNIT=/etc/systemd/system/openrung-egress-limit.service
    SYSTEMD_RUN_DIR=/run/systemd/system
    DASHBOARD_BIN=/usr/local/bin/openrung-relay
    DASHBOARD_MARKER='installed by OpenRung volunteer-up.sh'
    CONTACT_QUESTION="volunteer-up: contact email for this relay (Optional, we will only contact you if there is an issue with your relay)"
    # A terminal has someone to open the port while we wait; automation
    # (cloud-init, a non-interactive shell) gets the verdict once and moves on.
    if [ -t 1 ]; then REACHABILITY_WAIT_DEFAULT=600; else REACHABILITY_WAIT_DEFAULT=0; fi
    REACHABILITY_WAIT="${OPENRUNG_REACHABILITY_WAIT:-$REACHABILITY_WAIT_DEFAULT}"
    case "$REACHABILITY_WAIT" in *[!0-9]* | '') die "OPENRUNG_REACHABILITY_WAIT must be a whole number of seconds" ;; esac
    TCP_TUNING="${OPENRUNG_TCP_TUNING:-1}"
    case "$TCP_TUNING" in 0 | 1) ;; *) die "OPENRUNG_TCP_TUNING must be 0 or 1" ;; esac
    # Same rule as egress-limit's own rate check, enforced before anything runs.
    NEW_DEST_RATE="${OPENRUNG_NEW_DEST_RATE:-10}"
    case "$NEW_DEST_RATE" in
        off) ;;
        '' | *[!0-9]* | 0*) die "OPENRUNG_NEW_DEST_RATE must be a positive whole number or 'off'" ;;
    esac
    ACCESS_ADDRESS="${OPENRUNG_ACCESS_ADDRESS:-1}"
    case "$ACCESS_ADDRESS" in 0 | 1) ;; *) die "OPENRUNG_ACCESS_ADDRESS must be 0 or 1" ;; esac
    DASHBOARD="${OPENRUNG_DASHBOARD:-1}"
    case "$DASHBOARD" in 0 | 1) ;; *) die "OPENRUNG_DASHBOARD must be 0 or 1" ;; esac
    SYSTEMD_UNIT_DIR=/etc/systemd/system
    LABEL_RULES="use only English letters, digits, Chinese characters, '.', '_', '-', and at most 63 characters, with each Chinese character counting as two"
    CONTAINER=openrung-relay
    OLD_CONTAINER=openrung-relay-old
    NEW_CONTAINER=openrung-relay-new
    TRANSACTION_ACTIVE=0
    HAD_PREVIOUS=0
    OLD_ID=""
    CANDIDATE_ID=""

    [ "$(id -u)" = 0 ] \
        || die "must run as root — rerun as:  curl -fsSL .../volunteer-up.sh | sudo sh"

    # Operator-set values end up in an env file and in docker arguments; refuse
    # whitespace and control characters (an embedded newline would inject extra
    # variables into the file). case patterns match the whole string, so a
    # value containing a newline cannot sneak past a per-line check.
    case "$BROKER_URL" in *[![:graph:]]* | '') die "OPENRUNG_BROKER_URL is empty or contains whitespace/control characters" ;; esac
    case "$IMAGE" in *[!A-Za-z0-9:/@._-]* | '') die "OPENRUNG_IMAGE contains unexpected characters" ;; esac
    if [ -n "${OPENRUNG_LABEL:-}" ]; then
        validate_label "$OPENRUNG_LABEL" \
            || die "OPENRUNG_LABEL is not a valid relay name: $LABEL_RULES"
    fi
    if [ -n "${OPENRUNG_OPERATOR_CONTACT:-}" ]; then
        validate_contact "$OPENRUNG_OPERATOR_CONTACT" \
            || die "OPENRUNG_OPERATOR_CONTACT must be an email address without spaces, at most 128 characters"
    fi

    # The Foundation conversion workflow deliberately uses this same canonical
    # env path. A Foundation token is therefore an ownership boundary, not an
    # override this volunteer-only helper may preserve. Reject the key itself
    # (even empty or duplicated) before installing Docker, pulling an image, or
    # touching a container; Docker's last-duplicate-wins semantics must not let
    # an ambiguous credential file be mistaken for volunteer state.
    assert_volunteer_env
    if [ -e /etc/openrung/volunteer.env ] || [ -L /etc/openrung/volunteer.env ]; then
        die "legacy /etc/openrung/volunteer.env found; migrate its settings into $ENV_FILE (see deploy/relay/README.md) and remove it, then re-run"
    fi

    # Ask first, while the operator who just ran the command is still at the
    # terminal: a fresh host spends the next minutes installing and pulling.
    # Only a first run asks (relay.env is authoritative afterwards), and a set
    # OPENRUNG_OPERATOR_CONTACT — even an empty one — answers the question.
    OPERATOR_CONTACT="${OPENRUNG_OPERATOR_CONTACT:-}"
    if [ ! -f "$ENV_FILE" ] && [ -z "${OPENRUNG_OPERATOR_CONTACT+set}" ] && have_terminal; then
        ask_operator_contact
    fi

    # Same package the Foundation fleet bootstrap installs (its user-data
    # user-data). On non-apt distros, installing Docker is the volunteer's step.
    if ! command -v docker >/dev/null 2>&1; then
        if command -v apt-get >/dev/null 2>&1; then
            export DEBIAN_FRONTEND=noninteractive
            run_step "updating package lists to install docker.io" \
                apt-get -o DPkg::Lock::Timeout=300 update </dev/null \
                || die "apt-get update failed"
            run_step "installing docker.io (this can take a few minutes)" \
                apt-get -o DPkg::Lock::Timeout=300 install -y docker.io </dev/null \
                || die "could not install docker.io"
            if command -v systemctl >/dev/null 2>&1; then systemctl enable --now docker; fi
        else
            die "docker is not installed and this is not an apt-based system; install Docker (https://docs.docker.com/engine/install/) and re-run"
        fi
    fi

    docker_names="$(docker ps -a --format '{{.Names}}' 2>/dev/null)" \
        || die "could not inspect Docker containers; is the Docker daemon running?"

    # Legacy artifacts mean an old deploy/volunteer setup is (or was) serving
    # here; both would contend for port 443 on the host network, and
    # the Foundation fleet tooling refuses hosts carrying them. Refuse rather than guess —
    # the migration steps are in deploy/relay/README.md.
    if printf '%s\n' "$docker_names" | grep -qx openrung-volunteer; then
        die "legacy 'openrung-volunteer' container found; migrate it first (see deploy/relay/README.md), or remove it with: docker rm -f openrung-volunteer"
    fi
    if printf '%s\n' "$docker_names" | grep -qx "$OLD_CONTAINER" \
        || printf '%s\n' "$docker_names" | grep -qx "$NEW_CONTAINER"; then
        die "an interrupted relay update is present; refusing to guess between '$OLD_CONTAINER' and '$NEW_CONTAINER'. Inspect them, restore the known-good container as '$CONTAINER', and re-run"
    fi

    # An existing openrung-relay container this script did not set up — a
    # Compose project (docker-compose.yml pins the same container name) or a
    # hand-run container with its settings in docker -e arguments — must not be
    # silently destroyed: recreating it from $ENV_FILE would rotate its relay
    # identity and drop its settings.
    LIVE_EXISTS=0
    if printf '%s\n' "$docker_names" | grep -qx "$CONTAINER"; then
        LIVE_EXISTS=1
        compose_project="$(container_inspect -f '{{index .Config.Labels "com.docker.compose.project"}}' "$CONTAINER" 2>/dev/null)" \
            || die "could not inspect existing '$CONTAINER' container"
        if [ -n "$compose_project" ]; then
            die "existing '$CONTAINER' container is managed by docker compose (project '$compose_project'); update it with compose (see deploy/relay/README.md) instead of this script"
        fi
        if [ ! -f "$ENV_FILE" ]; then
            die "existing '$CONTAINER' container was not set up by this script (no $ENV_FILE); refusing to replace it — its identity and settings live only in that container. To hand management to this script, remove it first: docker rm -f $CONTAINER"
        fi
        foundation_container_marker="$(container_foundation_marker "$CONTAINER")" \
            || die "could not inspect '$CONTAINER' for Foundation ownership"
        [ -z "$foundation_container_marker" ] \
            || die "existing '$CONTAINER' carries OPENRUNG_FOUNDATION_TOKEN; this host is Foundation-managed — use the Foundation fleet tooling"
        live_running="$(container_inspect -f '{{.State.Running}}' "$CONTAINER" 2>/dev/null)" \
            || die "could not inspect whether '$CONTAINER' is running"
        [ "$live_running" = true ] \
            || die "existing '$CONTAINER' is not running; inspect and recover it before attempting an update"
    fi

    # Pull before naming: choose_label asks this image for the name, and the
    # env file written below must record whatever it returns.
    run_step "pulling $IMAGE" docker pull "$IMAGE" \
        || die "could not pull $IMAGE"

    # Settle the name before changing the host or stopping a working relay: a
    # refused name ends the run here. A name already in the env file is checked
    # too: it may have been edited by hand, and this image may be older than the
    # one it was saved for. The relay trims the name, so spaces around a hand-edited one do not count.
    effective_label=""
    if [ -f "$ENV_FILE" ]; then
        effective_label="$(sed -n 's/^OPENRUNG_LABEL=//p' "$ENV_FILE" | tail -1 \
            | LC_ALL=C sed -e 's/^[[:space:]]*//' -e 's/[[:space:]]*$//')" || effective_label=""
    fi
    if [ -z "$effective_label" ]; then
        choose_label
    else
        validate_label "$effective_label" \
            || die "the name '$effective_label' saved in $ENV_FILE is not a valid relay name: $LABEL_RULES. Edit it and re-run"
        image_accepts_label "$effective_label" \
            || die "the relay image does not accept the name '$effective_label' saved in $ENV_FILE: $LABEL_RULES. Relay images from before Chinese names accept only the ASCII ones; use a newer image or edit the name, then re-run"
    fi

    # Before the relay registers: the broker probes the port in the
    # registration request, and a host firewall opened first passes it.
    open_host_firewall
    tune_tcp

    if [ -f "$ENV_FILE" ]; then
        log "reusing existing $ENV_FILE (stable relay identity preserved)"
        # Env files written before naming existed carry no label, and the
        # relay binary then generates a fresh random name on every restart
        # (cmd/relay/main.go) — the dashboard name churns. Pin one: the
        # OPENRUNG_LABEL override when given, else a generated name. Appending
        # is authoritative under docker's last-duplicate-wins --env-file
        # semantics and never rewrites the identity lines above it.
        if [ -z "$effective_label" ]; then
            append_env "OPENRUNG_LABEL=$LABEL"
            log "pinned relay name '${LABEL}' into $ENV_FILE (this relay was unnamed; its dashboard name changed on every restart)"
        elif [ -n "${OPENRUNG_LABEL:-}" ]; then
            log "note: OPENRUNG_LABEL does not change an existing name — edit $ENV_FILE and re-run instead"
        fi
        # Same rule as the name: a relay set up before contacts existed takes
        # OPENRUNG_OPERATOR_CONTACT once; an existing contact is never changed
        # and the question is never asked again.
        effective_contact="$(sed -n 's/^OPENRUNG_OPERATOR_CONTACT=//p' "$ENV_FILE" | tail -1)" || effective_contact=""
        if [ -z "$effective_contact" ] && [ -n "$OPERATOR_CONTACT" ]; then
            append_env "OPENRUNG_OPERATOR_CONTACT=$OPERATOR_CONTACT"
            log "saved operator contact '${OPERATOR_CONTACT}' in $ENV_FILE (sent privately to the broker; never published)"
        elif [ -n "$OPERATOR_CONTACT" ] && [ "$OPERATOR_CONTACT" != "$effective_contact" ]; then
            log "note: OPENRUNG_OPERATOR_CONTACT does not change an existing contact — edit $ENV_FILE and re-run instead"
        fi
        if [ -n "${OPENRUNG_BROKER_URL:-}" ] || [ -n "${OPENRUNG_PUBLIC_HOST:-}" ]; then
            log "note: OPENRUNG_* overrides do not change an existing $ENV_FILE — edit that file and re-run instead"
        fi
        # Diagnostics below must name the broker the relay actually uses: the
        # env file is authoritative, last occurrence wins (docker --env-file
        # semantics).
        effective_broker="$(sed -n 's/^OPENRUNG_BROKER_URL=//p' "$ENV_FILE" | tail -1)" || effective_broker=""
        if [ -n "$effective_broker" ]; then BROKER_URL="$effective_broker"; fi
    else
        PUBLIC_HOST="${OPENRUNG_PUBLIC_HOST:-}"
        if [ -z "$PUBLIC_HOST" ]; then
            PUBLIC_HOST="$(detect_public_ipv4)" || PUBLIC_HOST=""
            [ -n "$PUBLIC_HOST" ] \
                || die "could not auto-detect a public IPv4 address; re-run with OPENRUNG_PUBLIC_HOST=<public IP or DNS name>"
        else
            case "$PUBLIC_HOST" in *[!A-Za-z0-9.:-]* | '') die "OPENRUNG_PUBLIC_HOST contains unexpected characters" ;; esac
        fi

        umask 077
        install -d -m 700 "${ENV_FILE%/*}"
        # Minted once per host: the broker derives the stable relay ID from
        # this seed (spec openrung-relay-identity-v1), so the relay keeps one
        # identity across restarts and updates. The seed IS the relay's Ed25519
        # private key: it lives only in the root-owned 0600 env file and is
        # never echoed or traced.
        SEED="$(head -c 32 /dev/urandom | base64 | tr -d '\n')"
        [ -n "$SEED" ] || die "could not generate an identity seed"
        {
            printf 'OPENRUNG_BROKER_URL=%s\n' "$BROKER_URL"
            printf 'OPENRUNG_PUBLIC_HOST=%s\n' "$PUBLIC_HOST"
            printf 'OPENRUNG_IDENTITY_SEED=%s\n' "$SEED"
            printf 'OPENRUNG_LABEL=%s\n' "$LABEL"
            if [ -n "$OPERATOR_CONTACT" ]; then printf 'OPENRUNG_OPERATOR_CONTACT=%s\n' "$OPERATOR_CONTACT"; fi
            # The binary's default listen host is '::' (dual-stack, the fleet
            # posture). Pin the IPv4 wildcard only when the kernel has no IPv6
            # support at all, where a '::' bind cannot work.
            if [ ! -e /proc/net/if_inet6 ]; then printf 'OPENRUNG_LISTEN_HOST=0.0.0.0\n'; fi
        } >"$ENV_FILE.tmp"
        mv "$ENV_FILE.tmp" "$ENV_FILE"
        log "wrote $ENV_FILE (root-owned, mode 0600) with public host ${PUBLIC_HOST} and relay name '${LABEL}'"
        if [ -n "$OPERATOR_CONTACT" ]; then
            log "operator contact '${OPERATOR_CONTACT}' is sent privately to the broker and never published"
        fi
    fi
    setup_access_address

    # Updates are a recoverable transaction. Host networking prevents the old
    # and new relay from listening on 443 simultaneously, so retain the exact
    # previous container under OLD_CONTAINER, stop it, and verify a separately
    # named candidate. The exit/signal trap restores the old container on every
    # ordinary failure; only a verified candidate is promoted to the canonical
    # name, and the backup is removed last.
    assert_volunteer_env
    HAD_PREVIOUS=$LIVE_EXISTS
    if [ "$HAD_PREVIOUS" = 1 ]; then
        foundation_container_marker="$(container_foundation_marker "$CONTAINER")" \
            || die "could not recheck '$CONTAINER' for Foundation ownership"
        [ -z "$foundation_container_marker" ] \
            || die "existing '$CONTAINER' became Foundation-managed during preflight; use the Foundation fleet tooling"
        OLD_ID="$(container_id "$CONTAINER")" \
            || die "could not capture the identity of the existing '$CONTAINER' container"
        [ -n "$OLD_ID" ] || die "existing '$CONTAINER' returned an empty container ID"
    fi
    TRANSACTION_ACTIVE=1
    trap 'transaction_exit "$?"' 0
    trap 'exit 1' HUP INT TERM

    if [ "$HAD_PREVIOUS" = 1 ]; then
        docker rename "$CONTAINER" "$OLD_CONTAINER" >/dev/null \
            || die "could not preserve the previous relay as '$OLD_CONTAINER'"
        [ "$(container_id "$OLD_CONTAINER")" = "$OLD_ID" ] \
            || die "previous relay changed identity while it was being preserved"
        docker stop "$OLD_CONTAINER" >/dev/null \
            || die "could not stop the previous relay; automatic rollback will restore it"
    fi

    # Exact Foundation fleet container posture: drop every capability, re-add only
    # NET_BIND_SERVICE so the binary's cap_net_bind_service file capability can
    # bind the privileged public port 443 — deliberately NO
    # --security-opt no-new-privileges, which would make the kernel ignore file
    # capabilities and break that bind. Read-only rootfs; the only writable
    # path the relay needs is the generated xray config under the /tmp tmpfs.
    # Logs rotate at three 10 MB files: Docker's default json-file driver
    # never does, and a relay left running for months would fill its disk.
    # Create and capture the candidate ID before starting it. Unlike inferring
    # ownership from a name after `docker run` fails, this cannot claim or
    # remove a container concurrently created by another process.
    if ! CANDIDATE_ID="$(docker create --name "$NEW_CONTAINER" --restart unless-stopped \
        --network host --cap-drop ALL --cap-add NET_BIND_SERVICE --read-only --tmpfs /tmp \
        --log-driver json-file --log-opt max-size=10m --log-opt max-file=3 \
        --label org.openrung.managed-by=volunteer-up \
        --env-file "$ENV_FILE" \
        "$IMAGE")"; then
        CANDIDATE_ID=""
        die "the relay candidate could not be created; automatic rollback will restore the previous relay"
    fi
    [ -n "$CANDIDATE_ID" ] || die "relay candidate returned an empty container ID"
    [ "$(container_id "$NEW_CONTAINER")" = "$CANDIDATE_ID" ] \
        || die "relay candidate name does not resolve to the container this transaction created"
    docker start "$CANDIDATE_ID" >/dev/null \
        || die "the relay candidate failed to start; automatic rollback will restore the previous relay"

    if verify_candidate "$NEW_CONTAINER"; then
        :
    else
        [ "$?" -eq 2 ] \
            || die "the relay candidate failed verification; automatic rollback will restore the previous relay"
    fi

    # Recheck the exact objects and health immediately before committing. These
    # guards prevent a concurrent operator action from making the rollback
    # delete or rename a container other than the ones this transaction owns.
    [ "$(container_id "$NEW_CONTAINER")" = "$CANDIDATE_ID" ] \
        || die "relay candidate changed identity before commit"
    [ "$(container_inspect -f '{{.State.Running}} {{.RestartCount}}' "$NEW_CONTAINER" 2>/dev/null)" = "true 0" ] \
        || die "relay candidate stopped or restarted before commit"
    docker logs "$NEW_CONTAINER" 2>&1 | grep -qE 'registered relay|public endpoint unreachable' \
        || die "relay candidate registration evidence disappeared before commit"
    if [ "$HAD_PREVIOUS" = 1 ]; then
        [ "$(container_id "$OLD_CONTAINER")" = "$OLD_ID" ] \
            || die "previous relay changed identity before commit"
        [ "$(container_inspect -f '{{.State.Running}}' "$OLD_CONTAINER" 2>/dev/null)" = false ] \
            || die "previous relay restarted unexpectedly before commit"
    fi
    if container_exists "$CONTAINER"; then
        die "canonical container name '$CONTAINER' reappeared during the update"
    fi

    docker rename "$NEW_CONTAINER" "$CONTAINER" >/dev/null \
        || die "could not promote the verified relay candidate"
    TRANSACTION_ACTIVE=0
    trap - 0 HUP INT TERM

    if [ "$HAD_PREVIOUS" = 1 ]; then
        docker rm "$OLD_CONTAINER" >/dev/null \
            || die "the verified relay is live, but the stopped backup '$OLD_CONTAINER' could not be removed; inspect and remove that backup before the next update"
    fi

    log "installed: $CONTAINER is the live volunteer-class OpenRung relay on this host"
    apply_egress_limit
    report_reachability "$CONTAINER"
    DASHBOARD_READY=0
    if dashboard_supported "$CONTAINER"; then
        DASHBOARD_READY=1
        if install_dashboard_command; then
            log "  status:  sudo ${DASHBOARD_BIN##*/}   # live dashboard: people helped, data carried, time running"
        fi
    else
        remove_dashboard_command
    fi
    log "  logs:    docker logs -f $CONTAINER"
    log "  update:  re-run the same one-line command (identity in $ENV_FILE is preserved)"
    log "  remove:  docker rm -f $CONTAINER   # and delete $ENV_FILE to forget the relay identity"
    report_usage_page "$CONTAINER"
    final_label="$(sed -n 's/^OPENRUNG_LABEL=//p' "$ENV_FILE" | tail -1)" || final_label=""
    # Quoted heredoc: the art's backslashes and backtick stay literal. figlet
    # "standard", 47 columns — fits any 80-column terminal.
    cat <<'ART'

  ___  _ __   ___ _ __  _ __ _   _ _ __   __ _
 / _ \| '_ \ / _ \ '_ \| '__| | | | '_ \ / _` |
| (_) | |_) |  __/ | | | |  | |_| | | | | (_| |
 \___/| .__/ \___|_| |_|_|   \__,_|_| |_|\__, |
      |_|                                |___/

ART
    # Bold only when stdout is a terminal, so piped output stays plain text.
    if [ -t 1 ]; then
        thanks_bold=$(printf '\033[1m')
        thanks_reset=$(printf '\033[0m')
    else
        thanks_bold=''
        thanks_reset=''
    fi
    if [ -n "$final_label" ]; then
        printf "%sthank you for running '%s', together we will make the internet open again%s\n" \
            "$thanks_bold" "$final_label" "$thanks_reset"
    else
        printf '%sthank you for volunteering, together we will make the internet open again%s\n' \
            "$thanks_bold" "$thanks_reset"
    fi
    # Someone is watching: end on the live dashboard instead of a prompt. The
    # lines above stay on the terminal behind it and are there again after q.
    if [ "$DASHBOARD_READY" = 1 ] && [ "$DASHBOARD" = 1 ] && [ -t 1 ] && have_terminal; then
        open_dashboard "$CONTAINER"
    fi
}

main "$@"
