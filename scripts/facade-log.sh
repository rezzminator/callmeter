#!/usr/bin/env bash
# facade-log: every callmeter log line goes through internal/pluginlog. Counts, per Go file, the calls that go round
# it and compares them with scripts/facade-log.baseline; a count may only fall.
# usage: facade-log.sh [--measure]   exit 0 PASS, 1 FAIL, 2 ERROR
set -euo pipefail
export LC_ALL=C
cd "$(dirname "$0")/.."
baseline=scripts/facade-log.baseline
rule=".claude/rules/logging.md"
# shortcut: a stderr writer under a new name is missed, add its name here when one appears
# prints, writes to a stderr writer, the standard loggers, the door's constructors
pattern='\bfmt\.Print(f|ln)?\(|(^|[^.A-Za-z_])print(ln)?\(|os\.Stderr\.Write(String)?\(|io\.WriteString\(os\.Stderr\b|fmt\.Fprint(f|ln)?\((([A-Za-z]+\.)?[sS]tderr|screen|ioPanicOut)\b|^[[:space:]]*(import )?([A-Za-z_.]+ )?"log(/slog)?"$|\bpluginlog\.(New|For)\('
error() { echo "CHECK facade-log ERROR $1"; exit 2; }
files=$(git ls-files -co --exclude-standard -- 'cmd/*.go' 'internal/*.go' | grep -vE '_test\.go$|^internal/(pluginlog|testjail|wrappertest)/|^internal/callmeter/command/say\.go$' | while read -r file; do [ ! -e "$file" ] || echo "$file"; done) || error "git listed no Go file under cmd/ and internal/"
status=0
counts=$(printf '%s\n' "$files" | xargs grep -cHE "$pattern") || status=$?
[ "$status" -le 1 ] || [ "$status" -eq 123 ] || error "grep could not read a source file (status $status)"
[ "$(printf '%s\n' "$counts" | wc -l)" -eq "$(printf '%s\n' "$files" | wc -l)" ] || error "grep read fewer files than git listed"
now=$(printf '%s\n' "$counts" | awk -F: '$2 > 0 {print $1, $2}' | sort)
if [ "${1-}" = --measure ]; then
  if [ -f "$baseline" ]; then
    now=$(awk 'FILENAME == ARGV[1] {had[$1] = $2; next} $1 in had {print $1, ($2 < had[$1] ? $2 : had[$1])}' "$baseline" <(printf '%s\n' "$now"))
  fi
  printf '%s\n' "$now" > "$baseline"
  echo "CHECK facade-log MEASURE $(printf '%s\n' "$now" | awk '{n += $2} END {print n + 0}')"
  exit 0
fi
[ -f "$baseline" ] || error "no $baseline: write it with $0 --measure"
over=$(awk 'FILENAME == ARGV[1] {had[$1] = $2; next} $2 > had[$1] + 0 {printf "%s has %d, baseline %d; ", $1, $2, had[$1]}' "$baseline" <(printf '%s\n' "$now"))
if [ -n "$over" ]; then
  echo "CHECK facade-log FAIL ${over}log it with log.Record(pluginlog.Row{Level, Event, Msg, Where, Detail}), log being the pluginlog.Bound the entry point made (import \"github.com/rezzminator/callmeter/internal/pluginlog\"); a command's answer goes to stdout, its words to a person through say in internal/callmeter/command/say.go. Rule: $rule"
  exit 1
fi
echo "CHECK facade-log PASS $(printf '%s\n' "$now" | awk '{n += $2} END {print n + 0}') calls in $(printf '%s\n' "$now" | grep -c .) files, none above the baseline"
