// Package output renders CLI results, human-readable by default and JSON
// with --json.
package output

import (
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/dianwen/kata/cli/internal/apitypes"
)

// JSON writes v as indented JSON.
func JSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

// InstanceCreated renders the human-readable result of create-environment,
// including access instructions. jumpHost is the kata-server's host when it
// is remote ("" when local): SSH then reaches the instance IP by jumping
// through it.
func InstanceCreated(w io.Writer, inst *apitypes.Instance, privateKeyPath, jumpHost string) {
	fmt.Fprintf(w, "✓ Instance created\n\n")
	fmt.Fprintf(w, "  Environment:  %s\n", inst.Environment)
	fmt.Fprintf(w, "  Instance:     %s\n", inst.Name)
	fmt.Fprintf(w, "  ID:           %s\n", inst.ID)
	fmt.Fprintf(w, "  State:        %s\n", inst.State)
	fmt.Fprintf(w, "  vCPUs:        %d\n", inst.CPUs)
	fmt.Fprintf(w, "  Memory:       %dM\n", inst.MemoryMiB)
	fmt.Fprintf(w, "  Disk:         %dM\n", inst.DiskMiB)
	if inst.Kernel != "" {
		fmt.Fprintf(w, "  Kernel:       %s\n", abbrevSource(inst.Kernel))
	}
	if inst.Rootfs != "" {
		fmt.Fprintf(w, "  Rootfs:       %s\n", abbrevSource(inst.Rootfs))
	}
	fmt.Fprintf(w, "  IP:           %s\n", inst.IP)
	fmt.Fprintf(w, "\nAccess it:\n\n")
	if jumpHost != "" {
		fmt.Fprintf(w, "  ssh -i %s -J %s %s@%s\n", privateKeyPath, jumpHost, inst.SSH.User, inst.IP)
	} else {
		fmt.Fprintf(w, "  ssh -i %s %s@%s\n", privateKeyPath, inst.SSH.User, inst.IP)
	}
	fmt.Fprintf(w, "\nManage it:\n\n")
	fmt.Fprintf(w, "  kata expose %s <port>...   # open TCP ports at %s:<port>\n", inst.Name, inst.IP)
	fmt.Fprintf(w, "  kata list                        # all instances, grouped by env\n")
	fmt.Fprintf(w, "  kata destroy %-19s # tear down this instance\n", inst.Name)
}

// InstanceList renders instances as an aligned table, grouped by
// environment (the server's newest-first order is kept within a group).
func InstanceList(w io.Writer, instances []apitypes.Instance) {
	if len(instances) == 0 {
		fmt.Fprintln(w, "No instances.")
		return
	}
	sort.SliceStable(instances, func(i, j int) bool {
		return instances[i].Environment < instances[j].Environment
	})

	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "ENVIRONMENT\tNAME\tID\tSTATE\tIP\tCPUS\tMEMORY\tDISK\tCREATED")
	for _, inst := range instances {
		ip := inst.IP
		if ip == "" {
			ip = "-"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%d\t%dM\t%dM\t%s\n",
			inst.Environment, inst.Name, inst.ID, inst.State, ip,
			inst.CPUs, inst.MemoryMiB, inst.DiskMiB, age(inst.CreatedAt))
	}
	tw.Flush()
}

// InstancesDestroyed renders the result of kata destroy.
func InstancesDestroyed(w io.Writer, instances []apitypes.Instance) {
	for _, inst := range instances {
		fmt.Fprintf(w, "✓ Destroyed %s (%s)\n", inst.Name, inst.ID)
	}
}

// age renders how long ago t was, coarsely ("45s", "12m", "3h", "2d").
func age(t time.Time) string {
	d := time.Since(t)
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh", int(d.Hours()))
	default:
		return fmt.Sprintf("%dd", int(d.Hours()/24))
	}
}

// abbrevSource shortens digest image sources for display; URLs pass through.
func abbrevSource(s string) string {
	const shown = len("sha256:") + 12
	if strings.HasPrefix(s, "sha256:") && len(s) > shown {
		return s[:shown] + "…"
	}
	return s
}

// PortsExposed renders the result of kata expose. requested is this
// invocation's ports; inst.Ports is everything open.
func PortsExposed(w io.Writer, inst *apitypes.Instance, requested []int64) {
	fmt.Fprintf(w, "✓ Ports exposed\n\n")
	fmt.Fprintf(w, "  Instance:  %s\n", inst.Name)
	label := "  Open:    "
	for _, port := range requested {
		fmt.Fprintf(w, "%s  %s:%d\n", label, inst.IP, port)
		label = "           "
	}
	if len(inst.Ports) > len(requested) {
		fmt.Fprintf(w, "\n  All open ports: 22 (ssh)")
		for _, p := range inst.Ports {
			fmt.Fprintf(w, ", %d", p)
		}
		fmt.Fprintln(w)
	}
	fmt.Fprintf(w, "\nReachable from any client routed to the guest subnet — the local\nmachine is set up by build-and-start-server.sh; for others see\nserver/README.md.\n")
}
