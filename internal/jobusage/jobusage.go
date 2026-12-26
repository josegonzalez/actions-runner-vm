// Package jobusage measures in an instance how much CPU time, memory and disk a job uses.
package jobusage

import (
	"database/sql"
	"strconv"
	"strings"

	"github.com/josegonzalez/actions-runner-vm/internal/types"
)

// Path is the file in an instance with the numbers. Only root can write to its folder.
const Path = "/run/arvm/usage"

// Worker is the process of the Actions runner that exists while it has a job.
const Worker = "Runner.Worker"

// ReadCPU is a function for sh that prints the CPU time of an instance in microseconds, or
// nothing if it is not known. Its argument is the kind of the instance. Containers must not
// use the file for VMs, since it can have the time of the host. If they have no
// memory.current, cpu.stat is that of the host too.
const ReadCPU = `read_cpu() {
  if [ "$1" = vm ]; then
    read -r _ user nice system _ _ irq softirq _ </proc/stat &&
      echo $(((user + nice + system + irq + softirq) * 10000))
  elif [ -r /sys/fs/cgroup/memory.current ]; then
    while read -r name value; do
      if [ "$name" = usage_usec ]; then echo "$value"; fi
    done </sys/fs/cgroup/cpu.stat
  fi
}
`

// Script looks at the use of an instance every five seconds until the runner has ended,
// and keeps the numbers in the file. Its arguments are the kind of the instance, the ID
// of the runner's process, and the name of the process that exists while the runner has
// a job. CPU time counts from the last look before that process, or from the start if
// there is no name. The numbers are microseconds of CPU time, the most memory and the
// growth of the disk in bytes, and what the CPU time counts from, or - for each that is
// not known. There is no file until the
// second look, since the first one is before the runner does anything.
//
// As for the CPU time, containers must not use the files for VMs. A runner that has ended can stay as a zombie, which has no command line. The script must not contain
// single quotes.
const Script = ReadCPU + `kind=$1 runner=$2 worker=$3 file=` + Path + `
umask 077
mkdir -p "${file%/*}" && rm -f "$file" || exit
look() {
  local name value total= available=
  cpu=$(read_cpu "$kind") memory= disk=
  if [ "$kind" = vm ]; then
    while read -r name value _; do
      case $name in MemTotal:) total=$value ;; MemAvailable:) available=$value ;; esac
    done </proc/meminfo
    if [ -n "$total" ] && [ -n "$available" ]; then memory=$(((total - available) * 1024)); fi
    disk=$(df -Pk / | { read -r _ && read -r _ _ value _ && echo "$((value * 1024))"; })
  elif [ -r /sys/fs/cgroup/memory.current ]; then
    read -r memory </sys/fs/cgroup/memory.current
    while read -r name value; do
      case $name in active_file | inactive_file | slab_reclaimable) memory=$((memory - value)) ;; esac
    done </sys/fs/cgroup/memory.stat
  fi
}
has_job() {
  local name comm
  for comm in /proc/[0-9]*/comm; do
    if read -r name <"$comm" && [ "$name" = "$worker" ]; then return 0; fi
  done
  return 1
}
is_running() {
  local command=
  IFS= read -r -d "" command <"/proc/$runner/cmdline"
  [ -n "$command" ]
}
look
cpu_start= cpu_before=$cpu disk_start=$disk cpu_used= most_memory= most_disk=${disk:+0}
if [ -z "$worker" ]; then cpu_start=$cpu; fi
while sleep 5 && is_running; do
  look
  if [ -z "$cpu_start" ] && has_job; then cpu_start=$cpu_before; fi
  cpu_before=$cpu
  if [ -n "$cpu" ] && [ -n "$cpu_start" ]; then cpu_used=$((cpu - cpu_start)); fi
  if [ -n "$memory" ] && [ "$memory" -gt "${most_memory:--1}" ]; then most_memory=$memory; fi
  if [ -n "$disk" ] && [ -n "$disk_start" ]; then
    disk=$((disk - disk_start))
    if [ "$disk" -gt "$most_disk" ]; then most_disk=$disk; fi
  fi
  echo "${cpu_used:--} ${most_memory:--} ${most_disk:--} ${cpu_start:--}" >"$file.new" && mv -f "$file.new" "$file"
done
`

// Start is the end of a start script that has just started the runner in the background
// and has the kind of the instance as its fourth argument. The name of the process and an
// ampersand must follow. The script gets neither the output nor the environment of the
// start script, which can have secrets.
const Start = `nohup env -i PATH=/usr/sbin:/usr/bin:/sbin:/bin LC_ALL=C bash </dev/null >/dev/null 2>&1 -c '` + Script + `' arvm-usage "$4" "$!" `

// Kind returns the kind of a backend's instances for Script.
func Kind(t types.BackendType) string {
	switch t {
	case types.BackendIncusVM, types.BackendLXD, types.BackendFirecracker:
		return "vm"
	case types.BackendIncusContainer, types.BackendDocker, types.BackendOrbstack:
	}
	return "container"
}

// Numbers is what Script measured. Each of them can be missing.
type Numbers struct {
	CPU    sql.NullInt64 // Microseconds
	Memory sql.NullInt64 // Bytes
	Disk   sql.NullInt64 // Bytes
}

// Parse reads the line that Script wrote. The CPU time of the instance after the end of the
// job can follow, since the script can miss the last seconds. A job can change the line, so
// the numbers are all missing if it does not look as expected.
func Parse(line string) Numbers {
	fields := strings.Split(line, " ")
	var n [5]sql.NullInt64
	if len(fields) != len(n) && len(fields) != len(n)-1 {
		return Numbers{}
	}
	for i, field := range fields {
		if field == "-" {
			continue
		}
		number, err := strconv.ParseUint(field, 10, 50)
		if err != nil {
			return Numbers{}
		}
		n[i] = sql.NullInt64{Int64: int64(number), Valid: true}
	}
	if start, end := n[3], n[4]; n[0].Valid && start.Valid && end.Valid {
		n[0].Int64 = max(n[0].Int64, end.Int64-start.Int64)
	}
	return Numbers{CPU: n[0], Memory: n[1], Disk: n[2]}
}
