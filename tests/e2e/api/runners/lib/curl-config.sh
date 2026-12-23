#!/usr/bin/env bash
# Sourceable helpers for writing curl config (-K) lines.
#
# curl reads a double-quoted config value with backslash escapes, so a value is
# escaped before it goes between the quotes:
#   printf 'header = "X-Name: %s"\n' "$(curl_config_quote "$value")"
# A line break would end the config line early and turn the rest of the value into
# another option, so a value holding CR or LF is never written. A caller checks
# each value with curl_config_single_line before it starts, since a failure
# inside a command substitution does not stop the script.

# curl_config_single_line <name> <value> fails, naming <name>, when <value> holds
# a carriage return or a line feed.
curl_config_single_line() {
  case "$2" in
    *$'\n'* | *$'\r'*)
      echo "::error::$1 holds a line break, which a curl config line cannot carry" >&2
      return 1
      ;;
  esac
}

# curl_config_quote prints its argument with every backslash doubled and every
# double quote preceded by a backslash, so curl reads back exactly the argument.
# An argument holding a line break prints nothing and fails.
curl_config_quote() {
  curl_config_single_line "a curl config value" "$1" || return 1
  local value="${1//\\/\\\\}"
  printf '%s' "${value//\"/\\\"}"
}
