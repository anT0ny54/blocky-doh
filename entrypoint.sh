#!/bin/sh
# The signal and shutdown handlers below are only ever invoked through trap
# handlers, which ShellCheck cannot see.
# shellcheck disable=SC2317
set -eu

BLOCKY_PID=0
GATEWAY_PID=0
SLEEP_PID=0
SHUTDOWN_DONE=0

# The listener guard accepts only the project's fixed loopback DNS and HTTP
# scalar listeners. It recognizes list continuations only to reject values
# that would change the fixed listener cardinality. Extra TLS or
# HTTPS listeners and PROXY protocol are incompatible with this gateway.
# YAML aliases, merges, tags, block scalars, and multiline quoted values are
# refused because this small parser cannot safely resolve them.
# The guard runs awk under LC_ALL=C. It compares bytes (the UTF-8 byte-order
# mark is built with sprintf "%c"), and a UTF-8 locale in gawk would emit
# multi-byte characters for those values and miss the mark.
BLOCKY_CONFIG=/etc/blocky/config.yml
LC_ALL=C awk '
  BEGIN { single_quote = sprintf("%c", 39) }

  function trim_space(value) {
    gsub(/^[[:space:]]+|[[:space:]]+$/, "", value)
    return value
  }

  # Strip one matching pair of YAML double or single quotes. A value that is
  # not quoted at both ends, or is too short to be a quoted pair, is returned
  # unchanged.
  function unquote(value, first, last) {
    if (length(value) < 2) return value
    first = substr(value, 1, 1)
    last = substr(value, length(value), 1)
    if ((first == "\"" && last == "\"") || (first == single_quote && last == single_quote)) {
      return substr(value, 2, length(value) - 2)
    }
    return value
  }

  # A block scalar, or a double/single-quoted value that continues onto another
  # line, is valid YAML that this line-oriented guard cannot interpret.
  function unsupported_scalar(value, first, last) {
    if (value ~ /^[|>][0-9+-]*$/) return 1
    first = substr(value, 1, 1)
    last = substr(value, length(value), 1)
    return (first == "\"" || first == single_quote) && last != first
  }

  # Remove YAML comments only when # is outside a quoted scalar and is
  # preceded by whitespace. This keeps quoted '#' characters intact.
  function strip_yaml_comment(value, i, ch, quote, escaped) {
    quote = ""
    escaped = 0
    for (i = 1; i <= length(value); i++) {
      ch = substr(value, i, 1)
      if (quote == "\"") {
        if (ch == "\\" && !escaped) {
          escaped = 1
          continue
        }
        if (ch == "\"" && !escaped) quote = ""
        escaped = 0
      } else if (quote == single_quote) {
        if (ch == single_quote) {
          if (substr(value, i + 1, 1) == single_quote) {
            i++
            continue
          }
          quote = ""
        }
      } else if (ch == "\"" || ch == single_quote) {
        quote = ch
      } else if (ch == "#" && i > 1 && substr(value, i - 1, 1) ~ /[[:space:]]/) {
        return substr(value, 1, i - 1)
      }
    }
    return value
  }

  function is_ports_key(line) {
    return line ~ /^ports[[:space:]]*:/ ||
      line ~ /^"ports"[[:space:]]*:/ ||
      line ~ ("^" single_quote "ports" single_quote "[[:space:]]*:")
  }

  function is_listener_key(line) {
    return line ~ /^[[:space:]]+(dns|http|tls|https)[[:space:]]*:/ ||
      line ~ /^[[:space:]]+"(dns|http|tls|https)"[[:space:]]*:/ ||
      line ~ ("^[[:space:]]+" single_quote "(dns|http|tls|https)" single_quote "[[:space:]]*:")
  }

  function is_doh_path_key(line) {
    return line ~ /^[[:space:]]+dohPath[[:space:]]*:/ ||
      line ~ /^[[:space:]]+"dohPath"[[:space:]]*:/ ||
      line ~ ("^[[:space:]]+" single_quote "dohPath" single_quote "[[:space:]]*:")
  }

  function emit_values(value, count, values, i, item) {
    value = trim_space(strip_yaml_comment(value))
    if (value == "") return
    if (substr(value, 1, 1) == "[" && substr(value, length(value), 1) == "]") {
      value = substr(value, 2, length(value) - 2)
      count = split(value, values, ",")
    } else {
      values[1] = value
      count = 1
    }
    for (i = 1; i <= count; i++) {
      item = trim_space(unquote(trim_space(values[i])))
      # This small parser intentionally refuses aliases, anchors, tags, null
      # values and YAML merge keys rather than guessing at effective values.
      if (item ~ /^[&*!]/ || item ~ /(^|[[:space:]])[&*!][[:alnum:]_-]+/ ||
          item == "null" || item == "Null" || item == "NULL" || item == "~") {
        unsupported_yaml = 1
      }
      if (item != "") {
        if (listener == "dns" && listener_direct) dns_value_count++
        if (listener == "http" && listener_direct) http_value_count++
      }
    }
  }

  function is_boolean_scalar(value) {
    # Blocky configuration declares freeBind as a YAML bool. Quoted true/false
    # are YAML strings, so accepting them here would pass the guard but fail
    # the typed config decoder later.
    value = trim_space(strip_yaml_comment(value))
    return value == "true" || value == "false"
  }

  # Every field under ports other than the listeners is refused, except one
  # direct boolean freeBind, which may appear once. PROXY protocol and other
  # settings change how Blocky accepts connections, so they stay refused.
  function check_field(name, value) {
    if (name == "freeBind" && current_indent == ports_indent) free_bind_count++
    if (name != "freeBind" || current_indent != ports_indent || free_bind_count > 1 || !is_boolean_scalar(value)) {
      unsupported_yaml = 1
    }
  }

  {
    line = $0
    # Blocky (YAML) accepts a leading UTF-8 byte-order mark; strip it so the
    # guard reads the same first key that the parser does.
    if (NR == 1 && substr(line, 1, 3) == sprintf("%c%c%c", 239, 187, 191)) line = substr(line, 4)

    # Blocky merges multiple YAML documents in document order. This limited
    # line-oriented guard cannot safely resolve keys introduced or overridden
    # across documents, so reject document markers and YAML directives rather
    # than validating only one visible ports mapping.
    document_line = trim_space(strip_yaml_comment(line))
    if (document_line ~ /^---([[:space:]]|$)/ ||
        document_line ~ /^\.\.\.([[:space:]]|$)/ ||
        document_line ~ /^%YAML([[:space:]]|$)/ ||
        document_line ~ /^%TAG([[:space:]]|$)/) {
      unsupported_yaml = 1
      next
    }

    # Collect multi-line flow lists before interpreting their values. Otherwise
    # a privileged listener could be hidden on a continuation line.
    if (flow_pending) {
      flow_value = flow_value " " strip_yaml_comment(line)
      flow_trimmed = trim_space(flow_value)
      if (substr(flow_trimmed, length(flow_trimmed), 1) == "]") {
        emit_values(flow_value)
        flow_pending = 0
        flow_value = ""
      }
      next
    }

    # Refuse root-level YAML merge keys too. Even when an explicit ports
    # mapping would take precedence, resolving merged root mappings is outside
    # this deliberately small YAML subset.
    if (!inports && line ~ /^<<[[:space:]]*:/) {
      unsupported_yaml = 1
      next
    }

    if (is_ports_key(line)) {
      ports_block_count++
      ports_value = line
      sub(/^ports[[:space:]]*:[[:space:]]*/, "", ports_value)
      sub(/^"ports"[[:space:]]*:[[:space:]]*/, "", ports_value)
      sub(("^" single_quote "ports" single_quote "[[:space:]]*:[[:space:]]*"), "", ports_value)
      ports_value = trim_space(ports_value)
      if (ports_value != "" && substr(ports_value, 1, 1) != "#") {
        inline_ports = 1
        next
      }
      inports = 1
      listener = ""
      listener_direct = 0
      ports_indent = -1
      next
    }
    if (inports && line ~ /^[^[:space:]#]/) {
      inports = 0
      listener = ""
      listener_direct = 0
    }

    # The project configuration uses ordinary top-level mapping keys. YAML
    # also permits explicit, tagged, anchored, aliased, and escaped quoted
    # keys; those forms can decode to a second "ports" key while the simple
    # line-oriented guard sees only the safe literal mapping. Refuse those
    # top-level key forms rather than relying on the downstream YAML decoder
    # to resolve a duplicate or hidden listener mapping.
    if (!inports && (line ~ /^[&*!?]/ ||
        line ~ /^"[^"]*\\[^"]*"[[:space:]]*:/)) {
      unsupported_yaml = 1
      next
    }
    if (!inports || line ~ /^[[:space:]]*($|#)/) next

    # YAML forbids tab indentation. Blocky would fail to parse such a block, so
    # refuse it here as well, so the verdict matches the documented contract.
    if (line ~ /^ *\t/) {
      unsupported_yaml = 1
      next
    }

    if (line ~ /^[[:space:]]+<<[[:space:]]*:/ ||
        line ~ /^[[:space:]]+[&*!?]/) {
      # Merge keys, tagged/anchored/aliased keys, and explicit YAML mapping
      # keys can hide listener names from this deliberately small parser.
      unsupported_yaml = 1
      listener = ""
      listener_direct = 0
      next
    }

    prefix = line
    sub(/[^[:space:]].*$/, "", prefix)
    current_indent = length(prefix)
    if (ports_indent < 0) ports_indent = current_indent

    if (is_doh_path_key(line)) {
      value = line
      sub(/^[[:space:]]+/, "", value)
      if (substr(value, 1, 1) == "\"") {
        sub(/^"dohPath"[[:space:]]*:[[:space:]]*/, "", value)
      } else if (substr(value, 1, 1) == single_quote) {
        sub(("^" single_quote "dohPath" single_quote "[[:space:]]*:[[:space:]]*"), "", value)
      } else {
        sub(/^dohPath[[:space:]]*:[[:space:]]*/, "", value)
      }
      trimmed = trim_space(strip_yaml_comment(value))
      if (current_indent != ports_indent) {
        doh_path_invalid = 1
      } else {
        doh_path_count++
        if (unquote(trimmed) != "/dns-query") doh_path_invalid = 1
      }
      listener = ""
      listener_direct = 0
      next
    }

    if (is_listener_key(line)) {
      value = line
      sub(/^[[:space:]]+/, "", value)
      if (substr(value, 1, 1) == "\"") {
        sub(/^"(dns|http|tls|https)"[[:space:]]*:[[:space:]]*/, "", value)
      } else if (substr(value, 1, 1) == single_quote) {
        sub(("^" single_quote "(dns|http|tls|https)" single_quote "[[:space:]]*:[[:space:]]*"), "", value)
      } else {
        sub(/^(dns|http|tls|https)[[:space:]]*:[[:space:]]*/, "", value)
      }
      value = strip_yaml_comment(value)
      trimmed = trim_space(value)

      key = line
      sub(/^[[:space:]]+/, "", key)
      quote = substr(key, 1, 1)
      if (quote == "\"" || quote == single_quote) {
        key = substr(key, 2)
        sub((quote "[[:space:]]*:.*$"), "", key)
      } else {
        sub(/[[:space:]]*:.*$/, "", key)
      }
      listener = key
      listener_direct = current_indent == ports_indent
      if (!listener_direct) unsupported_yaml = 1
      # TLS/HTTPS are forbidden by key presence, even when YAML gives the
      # setting an empty or otherwise false-looking value.
      if ((listener == "tls" || listener == "https") && listener_direct) {
        forbidden_listener = 1
      }
      if (listener == "dns" && listener_direct) {
        dns_key_count++
        dns_exact = unquote(trimmed) == "127.0.0.1:5353"
      }
      if (listener == "http" && listener_direct) {
        http_key_count++
        http_exact = unquote(trimmed) == "127.0.0.1:8053"
      }

      # Block scalars and multi-line quoted values are valid YAML but are not
      # parsed by this small listener guard. Fail closed instead of skipping
      # their contents.
      if (unsupported_scalar(trimmed)) {
        unsupported_yaml = 1
        next
      }
      first = substr(trimmed, 1, 1)
      last = substr(trimmed, length(trimmed), 1)

      if (first == "[" && last != "]" && trimmed !~ /^\[[^]]+\]:[0-9]+$/) {
        flow_pending = 1
        flow_value = value
      } else {
        emit_values(value)
      }
      next
    }

    # A quoted/escaped or otherwise unfamiliar key may decode to a listener
    # name. The only additional supported field is freeBind, which must be a
    # direct scalar boolean; nested mappings, aliases, tags, and nulls are not
    # part of the accepted ports subset.
    key = trim_space(line)
    quote = substr(key, 1, 1)
    if (quote == "\"" || quote == single_quote) {
      rest = substr(key, 2)
      key_end = index(rest, quote)
      if (key_end > 0 && substr(rest, key_end + 1) ~ /^[[:space:]]*:/) {
        key_name = substr(rest, 1, key_end - 1)
        value = substr(rest, key_end + 1)
        sub(/^[[:space:]]*:[[:space:]]*/, "", value)
        check_field(key_name, value)
        listener = ""
        listener_direct = 0
        next
      }
    }

    if (line ~ /^[[:space:]]+[[:alnum:]_-]+[[:space:]]*:/) {
      key = trim_space(line)
      sub(/[[:space:]]*:.*$/, "", key)
      value = line
      sub(/^[[:space:]]+[[:alnum:]_-]+[[:space:]]*:[[:space:]]*/, "", value)
      check_field(key, value)
      listener = ""
      listener_direct = 0
      next
    }
    if (listener != "" && line ~ /^[[:space:]]+-[[:space:]]*/) {
      value = line
      sub(/^[[:space:]]*-[[:space:]]*/, "", value)
      value = strip_yaml_comment(value)
      trimmed = trim_space(value)
      if (unsupported_scalar(trimmed)) {
        unsupported_yaml = 1
        next
      }
      emit_values(value)
      next
    }

    # A scalar listener (or freeBind boolean) cannot have further indented
    # content. Reject plain continuations instead of accidentally interpreting
    # malformed YAML as a second valid scalar.
    if (line ~ /^[[:space:]]+/) {
      unsupported_yaml = 1
      listener = ""
      listener_direct = 0
      next
    }
  }

  END {
    # Blocky defaults ports.dns to 53. Require one exact scalar DNS listener,
    # one exact scalar HTTP backend, and one top-level ports mapping. Permit at
    # most one scalar ports.dohPath (if set), and reject extra TLS/HTTPS or
    # PROXY-protocol listeners and syntax this guard cannot resolve.
    if (flow_pending || inline_ports || unsupported_yaml || forbidden_listener ||
        ports_block_count != 1 || dns_key_count != 1 || dns_value_count != 1 || !dns_exact ||
        http_key_count != 1 || http_value_count != 1 || !http_exact ||
        doh_path_count > 1 || doh_path_invalid) exit 2
  }

' "$BLOCKY_CONFIG" || {
  # Fail closed: an unreadable, incomplete, or unsupported config must not
  # skip the listener-port guard.
  printf 'entrypoint: refusing to start: cannot safely validate the required loopback listener configuration in %s (unreadable, incomplete, conflicting, or unsupported YAML syntax)\n' "$BLOCKY_CONFIG" >&2
  exit 1
}
# The public listener must use a fixed, unprivileged TCP port. Port zero and
# a bare ':' are accepted by Go as requests for an ephemeral port, but the
# platform health check probes the configured port and would never reach it.
# One message for every rejected PORT value, shared by all checks below.
reject_public_port() {
  printf 'entrypoint: refusing to start: PORT must be one TCP port from 1024 through 65535 (blank selects 8080)\n' >&2
  exit 1
}

# Isolate locale-sensitive character classes so [[:space:]] has its ASCII
# POSIX meaning even when the container inherits a UTF-8 or other locale.
validate_public_port() (
  LC_ALL=C
  export LC_ALL
  port_value=${PORT:-}
  # Trim ASCII whitespace only (space, tab, LF, VT, FF, CR). main.go's
  # strings.TrimSpace also strips Unicode spaces such as U+00A0; those are
  # refused here instead, so an unusual PORT fails closed at startup.
  port_value=${port_value#"${port_value%%[![:space:]]*}"}
  port_value=${port_value%"${port_value##*[![:space:]]}"}
  [ -n "$port_value" ] || return 0
  case $port_value in
    :*) port_value=${port_value#:} ;;
  esac
  case $port_value in
    ''|*[!0-9]*)
      reject_public_port
      ;;
  esac
  # Remove the leading-zero prefix in one expansion instead of copying the
  # remaining string once per zero (which is quadratic for long PORT values).
  case $port_value in
    *[!0]*)
      zero_prefix=${port_value%%[!0]*}
      port_value=${port_value#"$zero_prefix"}
      ;;
    *) port_value= ;;
  esac
  if [ -z "$port_value" ] || [ "${#port_value}" -gt 5 ] ||
      [ "$port_value" -lt 1024 ] || [ "$port_value" -gt 65535 ]; then
    reject_public_port
  fi
)
validate_public_port

# The YAML guard above is the only configuration parser. It already requires
# exactly one scalar ports.http key at the fixed loopback backend address
# (127.0.0.1:8053), the same address the gateway dials, so a mismatch stops
# startup here instead of failing later.

# Create supervision state only after configuration guards pass, so a refused
# privileged-port configuration does not leave a stale directory in /tmp.
STATUS_ROOT="${TMPDIR:-/tmp}"
STATUS_DIR=$(umask 077; mktemp -d "$STATUS_ROOT/doh-gateway-status.XXXXXX")
FIRST_EXIT_STATUS="$STATUS_DIR/first-exit"

run_supervised() {
  child_pid=0
  forward_term() {
    trap '' INT TERM HUP
    if [ "$child_pid" -gt 0 ]; then
      kill -TERM "$child_pid" 2>/dev/null || :
      wait "$child_pid" 2>/dev/null || :
    fi
    exit 143
  }
  # A background job starts with SIGINT and SIGQUIT ignored, and POSIX shells
  # cannot trap an ignored signal, so only TERM and HUP are trapped here. HUP is
  # not ignored: a hangup sent to the process group would otherwise end this
  # subshell and orphan its child. The parent stops children with TERM (see
  # stop_pid) and handles INT and QUIT itself.
  trap forward_term TERM HUP
  "$@" &
  child_pid=$!
  status=0
  wait "$child_pid" || status=$?
  # Noclobber makes creation exclusive: whichever supervisor records a
  # completed child first publishes the status, even if both exit between
  # parent polls. The private directory prevents an outside writer racing it.
  ( set -C; printf '%s\n' "$status" > "$FIRST_EXIT_STATUS" ) 2>/dev/null || :
  exit "$status"
}

# Send TERM to one supervised process (if it was started) and reap it.
stop_pid() {
  [ "$1" -gt 0 ] || return 0
  kill -TERM "$1" 2>/dev/null
  wait "$1" 2>/dev/null
  return 0
}

shutdown() {
  # Idempotent: the INT/TERM handler and the EXIT trap can race, and a
  # normal child exit also routes through here; after the first run this
  # is a no-op instead of re-signalling already-reaped PIDs.
  if [ "$SHUTDOWN_DONE" -eq 1 ]; then
    return 0
  fi
  SHUTDOWN_DONE=1
  trap '' INT TERM HUP QUIT
  set +e
  # The poll loop may be blocked on its one-second sleep; stop it too, so it
  # does not outlive the entrypoint as an orphan. Then drain the gateway
  # before Blocky, so Blocky keeps answering while in-flight requests finish.
  stop_pid "$SLEEP_PID"
  stop_pid "$GATEWAY_PID"
  stop_pid "$BLOCKY_PID"
  rm -rf "$STATUS_DIR"
}

on_signal() {
  shutdown
  exit 0
}

trap on_signal INT TERM HUP QUIT
trap shutdown EXIT

run_supervised /blocky --config "$BLOCKY_CONFIG" &
BLOCKY_PID=$!
run_supervised /doh-gateway &
GATEWAY_PID=$!

while :; do
  if [ -s "$FIRST_EXIT_STATUS" ]; then
    status=$(cat "$FIRST_EXIT_STATUS")
    break
  fi
  # Wait on a background sleep instead of running it in the foreground: the
  # shell defers trap handlers until a foreground command finishes, so a plain
  # `sleep 1` delayed INT/TERM handling by up to a second. `wait` returns as
  # soon as a trapped signal arrives.
  sleep 1 &
  SLEEP_PID=$!
  wait "$SLEEP_PID" 2>/dev/null || :
  # The completed child has been reaped; do not let shutdown signal a stale
  # PID that the operating system may later reuse for an unrelated process.
  SLEEP_PID=0
done
exit "$status"
