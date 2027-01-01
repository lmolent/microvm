package kernel

import (
	"os"
	"strings"
	"testing"
)

// TestBaseFragmentContainerSupport pins the container kernel config:
// podman and k3s inside the guest need namespaces, cgroups (v2 via
// CGROUPS + MEMCG + CGROUP_SCHED in 6.x), overlayfs, bridge and seccomp
// built in — CONFIG_MODULES=n makes anything left as a module
// unavailable. The GUI fragment no longer duplicates this block.
func TestBaseFragmentContainerSupport(t *testing.T) {
	base, err := os.ReadFile("kernel.fragment")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"CONFIG_NAMESPACES=y",
		"CONFIG_USER_NS=y",
		"CONFIG_PID_NS=y",
		"CONFIG_NET_NS=y",
		"CONFIG_IPC_NS=y",
		"CONFIG_UTS_NS=y",
		"CONFIG_CGROUPS=y",
		"CONFIG_CGROUP_SCHED=y",
		"CONFIG_MEMCG=y",
		"CONFIG_CGROUP_PIDS=y",
		"CONFIG_CGROUP_DEVICE=y",
		"CONFIG_CGROUP_FREEZER=y",
		"CONFIG_OVERLAY_FS=y",
		"CONFIG_VETH=y",
		"CONFIG_BRIDGE=y",
		"CONFIG_BRIDGE_NETFILTER=y",
		"CONFIG_SECCOMP=y",
		"CONFIG_SECCOMP_FILTER=y",
		"CONFIG_BPF_SYSCALL=y",
		"CONFIG_CGROUP_BPF=y",
		"CONFIG_NETFILTER_XT_NAT=y",
		"CONFIG_NETFILTER_XT_TARGET_REDIRECT=y",
		// k3s (flannel vxlan CNI + kube-proxy -m comment rules)
		"CONFIG_VXLAN=y",
		"CONFIG_NETFILTER_XT_MATCH_COMMENT=y",
		// runc writes cpu.max for every container; without CFS bandwidth
		// the file does not exist and every pod fails RunContainerError.
		"CONFIG_CFS_BANDWIDTH=y",
		// CNI portmap / kube-proxy iptables rules use these xt matches;
		// missing ones fail sandbox setup with "Extension ... revision 0
		// not supported, missing kernel module?".
		"CONFIG_NETFILTER_XT_MATCH_MULTIPORT=y",
		"CONFIG_NETFILTER_XT_MATCH_CONNMARK=y",
		"CONFIG_NETFILTER_XT_TARGET_CONNMARK=y",
		"CONFIG_NETFILTER_XT_MATCH_OWNER=y",
		"CONFIG_NETFILTER_XT_MATCH_MAC=y",
		"CONFIG_NETFILTER_XT_TARGET_MARK=y",
	} {
		if !strings.Contains(string(base), want) {
			t.Errorf("kernel.fragment missing %s", want)
		}
	}
	gui, err := os.ReadFile("kernel-gui.fragment")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(gui), "CONFIG_OVERLAY_FS") {
		t.Error("kernel-gui.fragment duplicates the container block (now in kernel.fragment)")
	}
}
