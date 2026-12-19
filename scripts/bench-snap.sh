#!/usr/bin/env bash
# Measure how long `hostundo snap` takes on a big host, and how much memory and store it needs
# (issue #18). It builds a synthetic big host - tens of thousands of files under /etc, a hundred
# containers, optionally a few thousand extra packages - then runs `snap` a few times and
# reports, per run, the elapsed time, the peak memory from /usr/bin/time -v (when available)
# and the size of the store at /var/lib/hostundo.
#
# Only run this on a throwaway VM or container: it writes under /etc, creates containers and
# takes snapshots. The files and containers it makes are removed afterwards (also on failure);
# the snapshots it takes (labelled bench1, bench2, ...) and any packages it installs are left
# for you to inspect, so run it where that does not matter.
#
# Usage: sudo scripts/bench-snap.sh ./hostundo
#        sudo env BENCH_FILES=50000 BENCH_CONTAINERS=100 BENCH_PACKAGES=2000 BENCH_RUNS=3 \
#                scripts/bench-snap.sh ./hostundo
#
# BENCH_FILES      files to create under /etc/hu-bench (default 20000, a few KiB each)
# BENCH_CONTAINERS containers named hu-bench-N to create from BENCH_IMAGE (default 100;
#                  skipped if Docker is missing or its daemon is not running)
# BENCH_IMAGE      image for BENCH_CONTAINERS (default alpine:latest)
# BENCH_PACKAGES   extra packages to install in one transaction (default 0: a typical host
#                  already has hundreds, and the packages collector is a single dpkg-query or
#                  rpm call whose cost barely depends on the count; set it on a throwaway
#                  host to measure a host with a few thousand)
# BENCH_RUNS       snapshots to time (default 3)
# BENCH_COLD       1 (default) drops the page cache before the first run, so run 1 is the cold
#                  snapshot a new VM sees; later runs are warm, like snapshots in day-to-day use
#
# For per-collector numbers that need no root, Docker or systemd, see the benchmarks in
# internal/collect/bench_test.go:  go test ./internal/collect -run '^$' -bench . -benchmem
set -euo pipefail

BENCH_FILES=${BENCH_FILES:-20000}
BENCH_CONTAINERS=${BENCH_CONTAINERS:-100}
BENCH_PACKAGES=${BENCH_PACKAGES:-0}
BENCH_RUNS=${BENCH_RUNS:-3}
BENCH_IMAGE=${BENCH_IMAGE:-alpine:latest}
BENCH_COLD=${BENCH_COLD:-1}
STORE=/var/lib/hostundo
BENCH_DIR=/etc/hu-bench
PREFIX=hu-bench

CREATED_DIR=0
TMPD=
INSTALLED_PACKAGES=0

cleanup() {
	if [ "$CREATED_DIR" = 1 ]; then
		rm -rf "$BENCH_DIR"
	fi
	if command -v docker >/dev/null 2>&1; then
		docker ps -aq --filter "name=^${PREFIX}-" 2>/dev/null | while read -r id; do
			[ -n "$id" ] && docker rm -f -v "$id" >/dev/null 2>&1 || true
		done || true
	fi
	if [ -n "$TMPD" ] && [ -d "$TMPD" ]; then
		rm -rf "$TMPD"
	fi
}
trap cleanup EXIT

usage() {
	echo "usage: sudo scripts/bench-snap.sh path/to/hostundo" >&2
	echo "tune with BENCH_FILES, BENCH_CONTAINERS, BENCH_PACKAGES, BENCH_RUNS (see the header)" >&2
	exit 2
}

[ "$(id -u)" = 0 ] || { echo "run as root: sudo scripts/bench-snap.sh ./hostundo" >&2; exit 2; }
[ $# -le 1 ] || usage
[ -x "${1:-./hostundo}" ] || usage
BIN=$(realpath "${1:-./hostundo}")

is_count() {
	case $1 in
	'' | *[!0-9]*) return 1 ;;
	*) return 0 ;;
	esac
}
# Files, containers and packages may be 0 (skip that part); at least one run is required.
for v in "$BENCH_FILES" "$BENCH_CONTAINERS" "$BENCH_PACKAGES"; do
	is_count "$v" || { echo "BENCH_FILES, BENCH_CONTAINERS and BENCH_PACKAGES must be integers >= 0" >&2; exit 2; }
done
if ! is_count "$BENCH_RUNS" || [ "$BENCH_RUNS" -lt 1 ]; then
	echo "BENCH_RUNS must be an integer >= 1" >&2
	exit 2
fi
case $BENCH_COLD in
0 | 1) ;;
*)
	echo "BENCH_COLD must be 0 or 1" >&2
	exit 2
	;;
esac
if [ -e "$BENCH_DIR" ]; then
	echo "$BENCH_DIR already exists: refusing to touch a directory this script did not create" >&2
	exit 1
fi

TMPD=$(mktemp -d)
RESULTS=$TMPD/results
: >"$RESULTS"

warn() { echo "note: $*" >&2; }

store_bytes() {
	local out
	out=$(du -sb "$STORE" 2>/dev/null | awk '{print $1}' || true)
	if [ -n "$out" ]; then
		printf '%s' "$out"
	else
		printf '0'
	fi
}

blob_count() {
	local n
	n=$(find "$STORE/blobs" -type f 2>/dev/null | wc -l || true)
	printf '%s' "$n" | tr -d ' '
}

count_packages() {
	if command -v dpkg-query >/dev/null 2>&1; then
		local n
		n=$(dpkg-query -W -f='${db:Status-Abbrev}\n' 2>/dev/null | grep -c '^ii' || true)
		printf '%s' "$n"
	elif command -v rpm >/dev/null 2>&1; then
		rpm -qa 2>/dev/null | wc -l | tr -d ' '
	else
		printf 'n/a'
	fi
}

count_containers() {
	if command -v docker >/dev/null 2>&1 && docker info >/dev/null 2>&1; then
		docker ps -aq 2>/dev/null | wc -l | tr -d ' ' || true
	else
		printf 'n/a'
	fi
}

gen_files() {
	[ "$BENCH_FILES" -gt 0 ] || return 0
	mkdir -p "$BENCH_DIR"
	CREATED_DIR=1
	local small med large
	printf -v small 'a%.0s' {1..200}
	printf -v med 'b%.0s' {1..1500}
	printf -v large 'c%.0s' {1..6000}
	local i dir payload fname prevdir=
	for ((i = 0; i < BENCH_FILES; i++)); do
		printf -v dir '%s/d%03d' "$BENCH_DIR" $((i / 200))
		if [ "$dir" != "$prevdir" ]; then
			mkdir -p "$dir"
			prevdir=$dir
		fi
		case $((i % 3)) in
		0) payload=$small ;;
		1) payload=$med ;;
		*) payload=$large ;;
		esac
		printf -v fname 'f%06d.conf' "$i"
		printf '%s\n# file %s\n' "$payload" "$i" >"$dir/$fname"
	done
	# A symlink and an empty directory, as a real /etc has.
	ln -s d000/f000000.conf "$BENCH_DIR/current-link" 2>/dev/null || true
	mkdir -p "$BENCH_DIR/emptydir"
}

gen_containers() {
	[ "$BENCH_CONTAINERS" -gt 0 ] || return 0
	if ! command -v docker >/dev/null 2>&1; then
		warn "no docker command: skipping containers"
		return 0
	fi
	if ! docker info >/dev/null 2>&1; then
		warn "docker daemon not running: skipping containers"
		return 0
	fi
	if ! docker pull -q "$BENCH_IMAGE" >/dev/null 2>&1; then
		warn "could not pull $BENCH_IMAGE: skipping containers"
		return 0
	fi
	local i made=0
	for ((i = 0; i < BENCH_CONTAINERS; i++)); do
		if docker run -d --name "$PREFIX-$i" "$BENCH_IMAGE" tail -f /dev/null >/dev/null 2>&1; then
			made=$((made + 1))
		else
			warn "creating container $PREFIX-$i failed, stopping container setup"
			break
		fi
	done
	echo "created $made container(s) from $BENCH_IMAGE"
}

gen_packages() {
	[ "$BENCH_PACKAGES" -gt 0 ] || return 0
	local before
	before=$(count_packages)
	if command -v apt-get >/dev/null 2>&1 && command -v dpkg-query >/dev/null 2>&1; then
		apt-get update -qq >/dev/null 2>&1 || warn "apt-get update failed, package counts are as found"
		# Pick the smallest downloadable packages not yet installed (from apt's own lists,
		# plain, gz, xz or lz4 depending on the distribution): the goal is many entries in
		# the package database, not a desktop or a game. If no list can be read, fall back
		# to the first names apt-cache knows.
		dpkg-query -W -f='${binary:Package}\n' 2>/dev/null | awk -F: '{print $1}' | sort -u >"$TMPD/installed" || true
		local lists=(/var/lib/apt/lists/*_Packages*)
		local f
		for f in "${lists[@]}"; do
			case $f in
			*.lz4)
				if ! command -v lz4 >/dev/null 2>&1; then
					DEBIAN_FRONTEND=noninteractive apt-get install -y -qq lz4 >/dev/null 2>&1 || true
				fi
				;;
			esac
		done
		{
			for f in "${lists[@]}"; do
				[ -f "$f" ] || continue
				case $f in
				*.lz4) lz4 -dc "$f" 2>/dev/null || true ;;
				*.xz) xz -dc "$f" 2>/dev/null || true ;;
				*.gz) gzip -dc "$f" 2>/dev/null || true ;;
				*_Packages) cat "$f" ;;
				esac
			done
		} | awk '/^Package: /{p=$2} /^Size: /{if (p != "") print $2, p; p=""}' |
			sort -k2,2 -k1,1n | awk '!seen[$2]++' | sort -k1,1n | cut -d' ' -f2 |
			grep -Fvx -f "$TMPD/installed" | head -n "$BENCH_PACKAGES" >"$TMPD/wanted" || true
		if [ ! -s "$TMPD/wanted" ]; then
			warn "could not size-sort apt candidates, falling back to apt-cache names"
			apt-cache pkgnames 2>/dev/null | sort -u >"$TMPD/candidates" || true
			comm -23 "$TMPD/candidates" "$TMPD/installed" | head -n "$BENCH_PACKAGES" >"$TMPD/wanted" || true
		fi
		local want=()
		local line
		while read -r line; do
			if [ -n "$line" ]; then want+=("$line"); fi
		done <"$TMPD/wanted"
		if [ ${#want[@]} -gt 0 ]; then
			# One transaction; if some candidate conflicts, apt fails as a whole and the
			# host keeps its original packages. The count below is the honest result.
			if DEBIAN_FRONTEND=noninteractive apt-get install -y -qq --no-install-recommends "${want[@]}" >/dev/null 2>&1; then
				echo "apt transaction for ${#want[@]} candidate package(s) succeeded (dependencies included)"
			else
				warn "installing ${#want[@]} packages in one transaction failed; continuing with the packages already present"
			fi
		fi
	elif command -v dnf >/dev/null 2>&1; then
		local want=()
		local line
		while read -r line; do
			if [ -n "$line" ]; then want+=("$line"); fi
		done < <(dnf -q repoquery --queryformat '%{name}\n' 2>/dev/null | sort -u | head -n "$BENCH_PACKAGES" || true)
		if [ ${#want[@]} -gt 0 ]; then
			if dnf install -y -q "${want[@]}" >/dev/null 2>&1; then
				echo "installed ${#want[@]} package(s) in one dnf transaction"
			else
				warn "installing ${#want[@]} packages in one transaction failed; continuing with the packages already present"
			fi
		fi
	else
		warn "no apt or dnf found: skipping packages"
		return 0
	fi
	INSTALLED_PACKAGES=$(( $(count_packages) - before ))
	echo "packages: $before before, $(count_packages) after (+$INSTALLED_PACKAGES)"
}

etc_facts() {
	local files bytes
	files=$(find /etc -xdev -type f 2>/dev/null | wc -l | tr -d ' ' || true)
	bytes=$(du -sb /etc 2>/dev/null | awk '{print $1}' || true)
	printf '%s files, %s bytes' "$files" "${bytes:-unknown}"
}

echo "== hostundo bench-snap (issue #18)"
"$BIN" version || true
uname -srm 2>/dev/null || true
if [ -r /proc/meminfo ]; then grep '^MemTotal' /proc/meminfo || true; fi
if command -v nproc >/dev/null 2>&1; then echo "cpus: $(nproc)"; fi
echo "before: /etc has $(etc_facts); packages: $(count_packages); containers: $(count_containers)"

echo "== building the big host (files=$BENCH_FILES containers=$BENCH_CONTAINERS packages=$BENCH_PACKAGES)"
gen_files
gen_containers
gen_packages
echo "as measured: /etc has $(etc_facts); packages: $(count_packages); containers: $(count_containers)"

HAVE_TIME=0
if [ -x /usr/bin/time ]; then
	HAVE_TIME=1
else
	warn "no /usr/bin/time: reporting elapsed only, peak memory n/a"
fi

echo "== snapshots"
run=0
while [ "$run" -lt "$BENCH_RUNS" ]; do
	run=$((run + 1))
	cache=warm
	if [ "$run" -eq 1 ] && [ "$BENCH_COLD" = 1 ]; then
		cache=cold
		sync 2>/dev/null || true
		if (echo 3 >/proc/sys/vm/drop_caches) 2>/dev/null; then
			:
		else
			warn "could not drop caches (not a VM?): run 1 is not cold"
		fi
	fi
	label="bench$run"
	before_bytes=$(store_bytes)
	if [ "$HAVE_TIME" = 1 ]; then
		set +e
		/usr/bin/time -v -o "$TMPD/time.$run" "$BIN" snap -label "$label" >"$TMPD/out.$run" 2>"$TMPD/err.$run"
		code=$?
		set -e
		cat "$TMPD/out.$run" "$TMPD/err.$run"
		[ "$code" = 0 ] || { echo "FAIL: snapshot $run exited $code" >&2; exit 1; }
		elapsed=$(awk '/Elapsed \(wall clock\) time/{ t=$NF; n=split(t,p,":"); if (n==2) s=p[1]*60+p[2]; else if (n==3) s=p[1]*3600+p[2]*60+p[3]; else s=t; printf "%.2f", s }' "$TMPD/time.$run")
		rss=$(awk '/Maximum resident set size/{print $NF}' "$TMPD/time.$run")
		[ -n "$rss" ] || rss=n/a
	else
		start=$(date +%s%N)
		"$BIN" snap -label "$label"
		end=$(date +%s%N)
		elapsed=$(awk -v s="$start" -v e="$end" 'BEGIN{printf "%.2f", (e-s)/1000000000}')
		rss=n/a
	fi
	after_bytes=$(store_bytes)
	blobs=$(blob_count)
	printf '%s %s %s %s %s\n' "$run" "$elapsed" "$rss" "$after_bytes" "$blobs" >>"$RESULTS"
	echo "run $run ($cache): ${elapsed}s elapsed, max RSS ${rss} KiB, store ${after_bytes} bytes (+$((after_bytes - before_bytes))), blobs $blobs"
done

echo "== summary"
awk -v have_time="$HAVE_TIME" '
	{
		n++
		t[n]=$2
		if ($3 ~ /^[0-9]+$/) { r[++nr]=$3 }
	}
	END {
		if (!n) exit
		min=t[1]; max=t[1]; sum=0
		for (i=1; i<=n; i++) { sum+=t[i]; if (t[i]<min) min=t[i]; if (t[i]>max) max=t[i] }
		printf "runs: %d, elapsed min %.2f s, max %.2f s, avg %.2f s\n", n, min, max, sum/n
		if (have_time && nr) {
			rmin=r[1]; rmax=r[1]; rsum=0
			for (i=1; i<=nr; i++) { rsum+=r[i]; if (r[i]<rmin) rmin=r[i]; if (r[i]>rmax) rmax=r[i] }
			printf "peak memory (max RSS): min %s KiB, max %s KiB, avg %s KiB\n", rmin, rmax, rsum/nr
		}
	}' "$RESULTS"
if [ -s "$RESULTS" ]; then
	first_bytes=$(awk 'NR==1{print $4}' "$RESULTS")
	last_bytes=$(awk 'END{print $4}' "$RESULTS")
	last_blobs=$(awk 'END{print $5}' "$RESULTS")
	echo "store: ${last_bytes} bytes after the last run (grew $((last_bytes - first_bytes)) bytes from after run 1 to the end), blobs: $last_blobs"
fi
echo "notes:"
echo "  run 1 (BENCH_COLD=1) stores every file's content as blobs; later runs store no new"
echo "  blobs when nothing changed (blob count unchanged) and add one snapshot JSON each,"
echo "  whose size grows with the number of items recorded."
echo "  the generated files and containers were removed on exit; the snapshots (bench1..bench$BENCH_RUNS)"
echo "  and any packages installed above are left in place. Post the table above to issue #18."
