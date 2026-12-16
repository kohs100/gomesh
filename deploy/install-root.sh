#!/usr/bin/env bash
# gomesh root install: everything that needs root, once per host.
# See deployment.md. Safe to run again (idempotent).
#
#   install-root.sh --ssh-key KEY --prefix PREFIX --tun NAME [--open-port PORT]...
#
#   --ssh-key KEY      public key (or a file holding it) for the gomesh account
#   --prefix PREFIX    overlay prefix from the registry, a /64 ending in "::",
#                      e.g. fd00:1234:5678::/64 (its :: becomes the TUN address)
#   --tun NAME         TUN device name, e.g. gomesh0 (the tun listener's device)
#   --open-port PORT   open PORT for TCP and UDP (repeat; only for nodes with
#                      registry endpoints, such as relays)
#
# Afterwards, as the gomesh user: install the binary to /opt/gomesh/bin,
# run keygen, place config.yaml, enable the user service (deployment.md).
set -euo pipefail

user=gomesh
home=/var/lib/gomesh
bindir=/opt/gomesh/bin

die() { echo "install-root: $*" >&2; exit 1; }
usage() { sed -n '2,15p' "$0" | sed 's/^# \{0,1\}//'; exit 2; }

ssh_key="" prefix="" tun="" ports=()
while [ $# -gt 0 ]; do
	case "$1" in
	--ssh-key) ssh_key=${2:-}; shift 2 ;;
	--prefix) prefix=${2:-}; shift 2 ;;
	--tun) tun=${2:-}; shift 2 ;;
	--open-port) ports+=("${2:-}"); shift 2 ;;
	-h | --help) usage ;;
	*) die "unknown argument: $1" ;;
	esac
done

[ "$(id -u)" -eq 0 ] || die "run as root"
[ -n "$ssh_key" ] && [ -n "$prefix" ] && [ -n "$tun" ] || usage
if [ -f "$ssh_key" ]; then
	ssh_key=$(cat "$ssh_key")
fi
case "$ssh_key" in
ssh-* | ecdsa-* | sk-*) ;;
*) die "--ssh-key does not look like a public key" ;;
esac
[ "$(printf '%s\n' "$ssh_key" | wc -l)" -eq 1 ] || die "--ssh-key must be a single key"
case "$prefix" in
*::/64) ;;
*) die "--prefix must be a /64 written with a trailing '::', e.g. fd00:1234:5678::/64" ;;
esac
tun_addr="${prefix%/64}" # <prefix>::, reserved for the TUN device
[ ${#tun} -lt 16 ] && [[ "$tun" =~ ^[A-Za-z0-9_.-]+$ ]] || die "--tun must be a device name under 16 characters"
for port in "${ports[@]}"; do
	[[ "$port" =~ ^[0-9]+$ ]] && [ "$port" -ge 1 ] && [ "$port" -le 65535 ] || die "invalid port: $port"
done
ip=$(command -v ip) || die "the ip command (iproute2) is required"
command -v systemctl >/dev/null || die "systemd is required"

echo "== user and group $user"
if ! id "$user" >/dev/null 2>&1; then
	useradd --system --user-group --home-dir "$home" --create-home --shell /bin/bash "$user"
fi
install -d -m 0710 -o "$user" -g "$user" "$home"
install -d -m 0700 -o "$user" -g "$user" "$home/.ssh" "$home/.config" "$home/.config/gomesh"
keys="$home/.ssh/authorized_keys"
touch "$keys"
grep -qxF "$ssh_key" "$keys" || printf '%s\n' "$ssh_key" >>"$keys"
chown "$user:$user" "$keys"
chmod 0600 "$keys"
loginctl enable-linger "$user"

echo "== $bindir and /usr/local/bin/gomesh"
install -d -m 0755 /opt/gomesh
install -d -m 0755 -o "$user" -g "$user" "$bindir"
ln -sfn "$bindir/gomesh" /usr/local/bin/gomesh

echo "== TUN device $tun ($tun_addr, route $prefix)"
cat >/etc/systemd/system/gomesh-tun.service <<EOF
[Unit]
Description=gomesh TUN device $tun
# Before the gomesh user's manager (linger) starts the daemon.
Before=systemd-user-sessions.service

[Service]
Type=oneshot
RemainAfterExit=yes
ExecStartPre=-$ip link delete $tun
ExecStart=$ip tuntap add dev $tun mode tun user $user
ExecStart=$ip link set $tun mtu 1280 up
ExecStart=$ip -6 addr add $tun_addr/128 dev $tun nodad
ExecStart=$ip -6 route add $prefix dev $tun
ExecStop=$ip link delete $tun

[Install]
WantedBy=multi-user.target
EOF
systemctl daemon-reload
systemctl enable gomesh-tun.service
# Recreates the device on every run (ExecStartPre deletes it), so a rerun
# also applies a changed prefix or address.
systemctl restart gomesh-tun.service
# A daemon attached to the old device keeps a dead file descriptor: restart it.
systemctl --user --machine="$user@" try-restart gomesh.service 2>/dev/null || true

if [ ${#ports[@]} -gt 0 ]; then
	echo "== firewall: ${ports[*]} (tcp and udp)"
	if systemctl is-active --quiet firewalld; then
		for port in "${ports[@]}"; do
			firewall-cmd --quiet --permanent --add-port="$port/tcp" --add-port="$port/udp"
		done
		firewall-cmd --quiet --reload
	elif command -v ufw >/dev/null && ufw status | grep -q '^Status: active'; then
		for port in "${ports[@]}"; do
			ufw allow "$port/tcp" >/dev/null
			ufw allow "$port/udp" >/dev/null
		done
	else
		echo "   no active firewalld or ufw: make sure ${ports[*]} are reachable (tcp and udp)"
	fi
fi

cat <<EOF
== done
Next, as $user (ssh $user@<host>):
  install the binary to $bindir/gomesh
  gomesh keygen ~/.config/gomesh/identity.key     # prints the peer ID for the registry
  place ~/.config/gomesh/config.yaml with a listener {type: tun, device: $tun}
  systemctl --user enable --now gomesh
To let a local user run the gomesh CLI: usermod -aG $user <user>
EOF
