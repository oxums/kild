#!/bin/sh
# Removes everything net/bridge created with a name prefix (default kild-net-,
# the net agent's prefix on the shared WSL test host): interfaces, namespaces,
# /etc/netns entries and the nftables table. Touches nothing else.
#   sudo sh cleanup.sh [prefix]
P="${1:-kild-net-}"
case "$P" in kild-*) ;; *) echo "refusing: prefix must start with kild-" >&2; exit 2 ;; esac
for l in $(ip -o link show | awk -F': ' '{print $2}' | cut -d@ -f1 | grep "^$P"); do ip link del "$l" 2>/dev/null && echo "removed link $l"; done
for n in $(ls /run/netns 2>/dev/null | grep "^$P"); do ip netns del "$n" && echo "removed netns $n"; done
for d in $(ls /etc/netns 2>/dev/null | grep "^$P"); do rm -rf "/etc/netns/$d" && echo "removed /etc/netns/$d"; done
for t in $(nft list tables 2>/dev/null | awk -v p="$P" '$3 ~ "^"p {print $2" "$3}' | tr ' ' ':'); do nft delete table "${t%%:*}" "${t#*:}" && echo "removed nft table $t"; done
exit 0
