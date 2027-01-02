package fixes

// decision says whether Kild may run a command of the catalog itself: check is
// the id of the check (checks.go) that does the same, else why says what speaks
// against it. Exactly one of the two is set.
type decision struct{ check, why string }

// Reasons that fit more than one command.
const (
	installs   = "it installs packages"
	changes    = "it changes how the machine is set up"
	services   = "it starts, stops or restarts a service"
	deletes    = "it deletes data"
	kildCLI    = "it is a command of the kild program, which needs your own sign-in"
	fillIn     = "it has a part you have to fill in"
	yourOwn    = "it is for your own computer or your image, not for this machine"
	incusWrite = "the incus program writes its settings folder the first time it runs"
)

// decisions is what somebody decided about every command of the catalog. The
// key is the command's exact text, so a changed command has no decision until it
// is looked at again, and a command without one is never run (TestDecisions).
//
// A check only reads, is quick, installs and changes nothing, and prints no
// secrets: no arguments of other programs (ps shows comm, never args), no
// environment, no address taken from an error's text.
var decisions = map[string]decision{
	// ---- the processor ----
	"lscpu":    {check: "cpu"},
	"uname -m": {check: "cpu-arch"},
	"grep -cE '^flags.*(vmx|svm)' /proc/cpuinfo":             {check: "cpu-virtualization"},
	"sudo modprobe -a kvm kvm_intel kvm_amd; ls -l /dev/kvm": {why: "it loads kernel modules"},
	"sudo modprobe -r vboxnetadp vboxnetflt vboxdrv":         {why: "it removes kernel modules, which stops VirtualBox"},

	// ---- memory, disks, limits ----
	"free -h && ps -eo pid,comm,rss --sort=-rss | head -n 15":              {check: "memory-top"},
	"free -h; sudo dmesg | tail -30":                                       {check: "memory-kernel"},
	"df -h / /var/lib && df -i / /var/lib":                                 {check: "disk-space"},
	"df -h /var/lib/kild-agent":                                            {check: "disk-space-agent"},
	"findmnt -t nfs,nfs4,ext4,xfs":                                         {check: "mounts"},
	"sudo dmesg | grep -iE 'i/o error|ext4|nvme|ata' | tail -20":           {check: "kernel-disks"},
	"sudo dmesg | grep -iE 'remount|EXT4-fs error|I/O error' | tail -n 20": {check: "kernel-remount"},
	"sysctl kernel.pid_max kernel.threads-max":                             {check: "process-limits"},
	"sudo journalctl --vacuum-size=200M":                                   {why: deletes + " (old log lines)"},
	"docker system prune":                                                  {why: deletes},
	"sudo kild agent images prune":                                         {why: deletes + " (images no service uses)"},
	"sudo kild agent images prune --min-age 1s":                            {why: deletes + " (images no service uses)"},
	"sudo fallocate -l 2G /swapfile && sudo chmod 600 /swapfile && sudo mkswap /swapfile && sudo swapon /swapfile && echo '/swapfile none swap sw 0 0' | sudo tee -a /etc/fstab":                                               {why: changes},
	"printf 'fs.inotify.max_user_watches=524288\\nfs.inotify.max_user_instances=1024\\n' | sudo tee /etc/sysctl.d/60-kild-inotify.conf && sudo sysctl --system":                                                                {why: changes},
	"sudo mkdir -p /etc/systemd/system/kild-agent.service.d && printf '[Service]\\nLimitNOFILE=1048576\\n' | sudo tee /etc/systemd/system/kild-agent.service.d/nofile.conf && sudo systemctl daemon-reload && " + restartAgent: {why: changes},

	// ---- cgroups, namespaces, the kernel's guards ----
	"stat -fc %T /sys/fs/cgroup":                            {check: "cgroup-version"},
	"cat /sys/fs/cgroup/cgroup.controllers":                 {check: "cgroup-controllers"},
	"sudo dmesg | grep -iE 'apparmor|seccomp' | tail -n 20": {check: "kernel-security"},
	"sysctl kernel.apparmor_restrict_unprivileged_userns user.max_user_namespaces; sudo dmesg | grep -i userns | tail -n 5": {check: "user-namespaces"},
	"sudo grubby --update-kernel=ALL --args=systemd.unified_cgroup_hierarchy=1 && sudo reboot":                              {why: "it changes how the machine starts, and restarts it"},
	"sudo update-grub && sudo reboot": {why: "it changes how the machine starts, and restarts it"},
	"sudo sed -i '1 s/$/ cgroup_enable=memory cgroup_memory=1/' /boot/firmware/cmdline.txt && sudo reboot":                                                             {why: "it changes how the machine starts, and restarts it"},
	"printf 'user.max_user_namespaces=15000\\nkernel.apparmor_restrict_unprivileged_userns=0\\n' | sudo tee /etc/sysctl.d/60-kild-userns.conf && sudo sysctl --system": {why: changes},
	"sudo usermod --add-subuids 100000-165535 --add-subgids 100000-165535 USER":                                                                                        {why: changes},
	"podman system migrate":         {why: "it stops containers"},
	host.Hint("enable", "apparmor"): {why: services},

	// ---- clock and network ----
	"timedatectl status": {check: "clock"},
	"resolvectl status; getent hosts registry-1.docker.io": {check: "dns"},
	"ping -c 3 1.1.1.1":                          {check: "internet"},
	"curl -sSI https://registry-1.docker.io/v2/": {check: "registry-reachable"},
	"sudo ss -ltnup":                             {check: "listeners"},
	"sudo ss -ltnup 'sport = :{1}'":              {check: "listeners-port"},
	"curl -v --max-time 5 telnet://{1}:{2}":      {why: "it connects to an address taken from the error's text, which anybody can write"},
	"sudo timedatectl set-ntp true":              {why: changes},
	"sudo ufw allow 51871/udp":                   {why: "it opens a port in the firewall"},
	"sudo apt-get install -y ca-certificates && sudo update-ca-certificates": {why: installs},
	"sudo dnf install -y ca-certificates && sudo update-ca-trust":            {why: installs},
	"sudo apt-get install -y iptables nftables":                              {why: installs},
	"sudo dnf install -y iptables-nft nftables":                              {why: installs},
	"sudo apt-get install -y linux-generic":                                  {why: installs},
	"sudo modprobe -a nf_tables br_netfilter && printf 'nf_tables\\nbr_netfilter\\n' | sudo tee /etc/modules-load.d/kild-net.conf": {why: "it loads kernel modules"},
	"sudo modprobe -a tun nft_fwd_netdev && printf 'tun\\nnft_fwd_netdev\\n' | sudo tee /etc/modules-load.d/kild-vm.conf":          {why: "it loads kernel modules"},
	"sudo modprobe -a veth bridge br_netfilter": {why: "it loads kernel modules"},
	agentEnv: {why: "it opens an editor"},

	// ---- container runtimes and virtual machines ----
	host.Logs("containerd", 100):                {check: "containerd-log"},
	"sudo journalctl -u incus -n 50 --no-pager": {check: "incus-log"},
	"incus version":                             {why: incusWrite},
	"sudo incus storage list":                   {why: incusWrite},
	"sudo incus storage info default":           {why: incusWrite},
	"sudo incus list --all-projects":            {why: incusWrite},
	"incus config set <container> security.nesting=true && incus restart <container>":                                                       {why: fillIn},
	`sudo sed -i '/^ProtectKernel\(Tunables\|Logs\)=/d' /etc/systemd/system/kild.service && sudo systemctl daemon-reload && ` + restartKild: {why: changes},
	host.Hint("start", "incus"):                       {why: services},
	host.Restart("incus"):                             {why: services},
	host.Hint("enable", "containerd"):                 {why: services},
	host.Hint("enable", "docker"):                     {why: services},
	"sudo systemctl enable --now podman.socket":       {why: services},
	restartAgent:                                      {why: services},
	"sudo apt-get install -y crun && " + restartAgent: {why: installs},
	"sudo dnf install -y crun && " + restartAgent:     {why: installs},
	"sudo apt-get update && sudo apt-get install -y runc crun && " + restartAgent:            {why: installs},
	"sudo dnf install -y runc crun && " + restartAgent:                                       {why: installs},
	"sudo usermod -aG docker kild && " + restartKild:                                         {why: changes},
	"sudo modprobe overlay && echo overlay | sudo tee /etc/modules-load.d/kild-overlay.conf": {why: "it loads kernel modules"},
	`sudo sh -c 'ns=kild-gvisor; for id in $(ctr -n "$ns" tasks ls | awk "NR>1 && \$3==\"STOPPED\" {print \$1}"); do ctr -n "$ns" containers info "$id" | grep -q "\"kild.started-ms\"" && continue; ctr -n "$ns" tasks delete "$id"; done'`: {why: deletes + " (stopped containers)"},

	// ---- images and builds ----
	`sed -i 's/\r$//' path/to/script.sh`:              {why: yourOwn},
	"file path/to/binary":                             {why: yourOwn},
	"RUN chmod +x /path/to/entrypoint.sh":             {why: yourOwn},
	"docker build .":                                  {why: yourOwn},
	"FROM --platform=$BUILDPLATFORM <image> AS build": {why: yourOwn},

	// ---- Kild itself ----
	"sudo lsof /var/lib/kild/kild.db*": {check: "kild-db-users"},
	restartKild:                        {why: services},
	"sudo chown -R kild:kild /var/lib/kild && " + restartKild:                                     {why: changes},
	host.Hint("stop", "kild") + " && sudo sqlite3 /var/lib/kild/kild.db 'PRAGMA integrity_check'": {why: "it stops Kild"},
	"sudo kild update":                                     {why: "it updates and restarts Kild"},
	"sudo kild agent status":                               {why: "it is for a machine whose agent does not answer, so nothing there could run it"},
	"kild doctor":                                          {why: kildCLI},
	"kild doctor --remote":                                 {why: kildCLI},
	"kild redeploy --no-cache":                             {why: kildCLI},
	"kild platforms <image>":                               {why: fillIn},
	"kild registry add docker.io":                          {why: kildCLI},
	"kild registry add <host>":                             {why: fillIn},
	"kild registry check <host>":                           {why: fillIn},
	"kild gpus":                                            {why: kildCLI},
	"kild nodes mesh":                                      {why: kildCLI},
	"kild nodes where":                                     {why: kildCLI},
	"kild nodes show <node>":                               {why: fillIn},
	"kild volumes move <volume> --plan":                    {why: fillIn},
	"kild volumes move <volume> --to <node>":               {why: fillIn},
	"kild volumes move <volume> --to <node> --use-copy":    {why: fillIn},
	"kild volumes move <volume> --to <node> --from-backup": {why: fillIn},
	"kild volumes delete-copy <volume> <node>":             {why: fillIn},
}

// decide puts the decision about each command on its step. What a step says
// about itself is replaced: only the table above makes a command runnable.
func decide(p *Pattern) {
	steps := make([]Step, len(p.Steps))
	for i, s := range p.Steps {
		d := decisions[s.Command]
		s = Step{Text: s.Text, Command: s.Command, Manual: d.why}
		if c, ok := checks[d.check]; ok {
			s.Check, s.Root = c.ID, c.Root
			if c.Port {
				s.Port = "{1}"
			}
		}
		steps[i] = s
	}
	p.Steps = steps
}
