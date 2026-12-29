package fake

// The apt fakes share the test package files with pacman. Names ending in
// :native are unqualified in those files; foreign instances keep their suffix.
// apt-get judges a transaction by the packages it leaves, with what they
// provide and conflict with ("meta"), and doesn't resolve dependencies: a
// simulated install without --no-remove only lists what it would install.
const aptScript = `#!/bin/sh
set -eu
dir=%DIR%
tool=$(basename "$0")
printf '%s %s\n' "$tool" "$*" >> "$dir/log"
touch "$dir/pkgs" "$dir/deps" "$dir/requires" "$dir/meta"
case $tool in
  apt-config)
    printf "EXT='%s/deps'\n" "$dir"
    exit 0 ;;
  dpkg) echo amd64; exit 0 ;;
  dpkg-query)
    while read -r p; do
      arch=amd64
      case $p in *:*) arch=${p#*:} ;; esac
      status='ii '
      if [ -f "$dir/status" ]; then
        s=$(awk -v name="$p" '$1 == name { print substr($0, length($1) + 2) }' "$dir/status")
        if [ -n "$s" ]; then status=$s; fi
      fi
      printf '%s\t%s\t%s\n' "${p%%:*}" "$arch" "$status"
    done < "$dir/pkgs"
    exit 0 ;;
esac
if [ -f "$dir/fail" ] && grep -qx "$tool" "$dir/fail"; then exit 1; fi
simulate=0
yes=0
exact=0
noremove=0
marks=
while [ "$#" -gt 0 ]; do
  case $1 in
    -s) simulate=1; shift ;;
    -y) yes=1; shift ;;
    -c) shift 2 ;;
    -f) marks=$2; shift 2 ;;
    -o)
      case $2 in
        Dir::State::extended_states=*) marks=${2#*=} ;;
        APT::Get::CallResolver=false) exact=1 ;;
      esac
      shift 2 ;;
    --no-remove) noremove=1; shift ;;
    -*) shift ;;
    *) break ;;
  esac
done
op=$1
shift
if [ "${1:-}" = -- ]; then shift; fi
drop() {
  awk -v name="$1" '$0 != name' "$dir/$2" > "$dir/$2.tmp"
  mv "$dir/$2.tmp" "$dir/$2"
}
# problems leaving arriving: unmet dependencies and conflicts afterwards
problems() {
  awk -v leaving=" $1 " -v arriving="$2" '
    BEGIN { n = split(arriving, a, " "); for (i = 1; i <= n; i++) after[a[i]] = before[a[i]] = 1 }
    FILENAME == ARGV[1] { before[$1] = 1; if (!index(leaving, " " $1 " ")) after[$1] = 1; next }
    FILENAME == ARGV[2] { who[++m] = $1; field[m] = $2; what[m] = $3; next }
    { from[++d] = $1; to[d] = $2 }
    function has(set, name, but,    i) {
      if (name in set && name != but) return 1
      for (i = 1; i <= m; i++)
        if (field[i] == "provides" && what[i] == name && who[i] in set && who[i] != but) return 1
      return 0
    }
    END {
      for (i = 1; i <= d; i++)
        if (from[i] in after && has(before, to[i]) && !has(after, to[i])) print " " from[i] " : Depends: " to[i]
      for (i = 1; i <= m; i++)
        if (field[i] == "conflicts" && who[i] in after && has(after, what[i], who[i])) print " " who[i] " : Conflicts: " what[i]
    }
  ' "$dir/pkgs" "$dir/meta" "$dir/requires"
}
required() {
  while read -r p d; do
    if grep -qxF "$p" "$dir/pkgs"; then echo "$d"; fi
  done < "$dir/requires"
}
case $op in
  show)
    for p in "$@"; do
      printf 'Package: %s\n\n' "${p%:native}"
    done ;;
  showmanual)
    grep -vxF -f "$dir/deps" "$dir/pkgs" || test "$?" -eq 1 ;;
  manual|auto|install|remove)
    if [ "$tool" = apt-get ] && [ "$simulate" = 0 ]; then
      test "${DEBIAN_FRONTEND:-}" = noninteractive
    fi
    if [ "$op" = auto ] && [ -n "$marks" ]; then
      for p in "$@"; do echo "${p%:native}"; done > "$marks"
      exit 0
    fi
    if [ "$op" = manual ] && [ -n "$marks" ]; then
      for p in "$@"; do
        awk -v name="${p%:native}" '$0 != name' "$marks" > "$marks.tmp"
        mv "$marks.tmp" "$marks"
      done
      exit 0
    fi
    leaving=
    arriving=
    for p in "$@"; do
      p=${p%%=*}
      case $op:$p in
        install:*-) p=${p%-}; leaving="$leaving ${p%:native}" ;;
        install:*) arriving="$arriving ${p%:native}" ;;
        remove:*) leaving="$leaving ${p%:native}" ;;
      esac
    done
    if [ "$exact$noremove" != 00 ]; then
      bad=$(problems "$leaving" "$arriving")
      if [ -n "$bad" ] && [ "$noremove" = 1 ]; then
        echo 'E: Packages need to be removed but remove is disabled.' >&2
        exit 100
      elif [ -n "$bad" ]; then
        printf 'The following packages have unmet dependencies:\n%s\n' "$bad"
        exit 100
      fi
    fi
    if [ "$yes" = 1 ] && [ -f "$dir/held" ]; then
      for p in $leaving; do
        if grep -qxF "$p" "$dir/held"; then
          echo 'E: Held packages were changed' >&2
          exit 100
        fi
      done
    fi
    for p in "$@"; do
      p=${p%%=*}
      if [ "$simulate" = 1 ]; then
        case $op:$p in
          install:*-) p=${p%-}; printf 'Remv %s [1]\n' "${p%:native}" ;;
          install:*) printf 'Inst %s (1)\n' "${p%:native}" ;;
          remove:*) printf 'Remv %s [1]\n' "${p%:native}" ;;
        esac
        continue
      fi
      act=$op
      case $op:$p in install:*-)
        act=remove
        p=${p%-}
        if [ -f "$dir/fail" ] && grep -qx "$tool-midway" "$dir/fail"; then exit 100; fi ;;
      esac
      p=${p%:native}
      drop "$p" deps
      case $act in
        auto) echo "$p" >> "$dir/deps" ;;
        install) grep -qxF "$p" "$dir/pkgs" || echo "$p" >> "$dir/pkgs" ;;
        remove) drop "$p" pkgs ;;
      esac
    done ;;
  autoremove)
    test "$simulate" = 1
    if [ -n "$marks" ]; then
      awk '
        FILENAME == ARGV[1] { auto[$1] = 1; next }
        FILENAME == ARGV[2] { if (!auto[$1]) keep[$1] = 1; next }
        { from[NR] = $1; to[NR] = $2 }
        END {
          do {
            changed = 0
            for (i in from)
              if (keep[from[i]] && !keep[to[i]]) { keep[to[i]] = 1; changed = 1 }
          } while (changed)
          for (p in auto) if (!keep[p]) print "Remv " p " [1]"
        }
      ' "$marks" "$dir/pkgs" "$dir/requires"
      exit 0
    fi
    required > "$dir/req"
    while read -r p; do
      if ! grep -qxF "$p" "$dir/req"; then printf 'Remv %s [1]\n' "$p"; fi
    done < "$dir/deps" ;;
  *) echo "fake apt: unsupported operation $op" >&2; exit 1 ;;
esac
`
