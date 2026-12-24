# Markdown report from a gsa JSON diff.
# Usage: jq -r --arg version v1.2.3 -f binary-size.jq diff.json

def fixed($digits):
  pow(10; $digits) as $p
  | (. * $p | round) as $n
  | "\($n / $p | floor)." + ("\($n % $p + $p)" | .[1:]);
def size:
  if . == 0 then "–"
  elif . >= 1e6 then "\(. / 1e6 | fixed(2)) MB"
  else "\(. / 1e3 | fixed(1)) kB" end;
def signed(f): if . < 0 then "−" + (-. | f) else "+" + f end;
def percent($from): . * 100 / $from | signed(fixed(1) + "%");
def icon: if .from == 0 then "🆕" elif .to == 0 then "🗑️" elif .diff > 0 then "🔺" else "🔻" end;
def table:
  "| | Package | Before | After | Change | % |",
  "|---|---|--:|--:|--:|--:|",
  (.[] | .from as $from
    | "| \(icon) | `\(.name)` | \(.from | size) | \(.to | size) | **\(.diff | signed(size))** | \(if $from == 0 or .to == 0 then "" else .diff | percent($from) end) |");

(.new_size - .old_size) as $total
| .old_size as $old
| (.packages // []
    | map(.from //= 0 | .to //= 0 | .diff = .to - .from | select((.diff | fabs) >= 1000))
    | sort_by(-(.diff | fabs))) as $changes
| ($changes | map(select((.diff | fabs) >= 5000))) as $large
| $changes[($large | length):] as $small
| if $total == 0 then "## ✅ Same size"
  else "## \(if $total > 0 then "🔺" else "🔻" end) \($total | signed(size)) (\($total | percent($old)))" end,
  "",
  "**\($old | size)** in \($version) → **\(.new_size | size)** in this pull request (`linux/amd64`)",
  "",
  "> Compared with the latest release, so this includes everything merged since \($version).",
  "",
  if $large == [] then "No package changed by 5 kB or more." else ($large | table) end,
  if $small == [] then empty else
    "", "<details>", "<summary>Smaller changes, 1 to 5 kB (\($small | length))</summary>", "",
    ($small | table), "", "</details>" end
