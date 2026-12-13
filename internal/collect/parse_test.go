package collect

import (
	"strings"
	"testing"

	"github.com/Chandan-yad/hostundo/internal/snapshot"
)

func TestParseSystemd(t *testing.T) {
	files := `nginx.service                enabled  enabled
apt-daily.service            static   -
ssh.service                  disabled enabled
evil.service                 masked   enabled
getty@.service               enabled  enabled
`
	units := `nginx.service     loaded    active   running Nginx
apt-daily.service loaded    inactive dead    Daily apt
ssh.service       loaded    failed   failed  OpenSSH
getty@tty1.service loaded   active   running Getty
systemd-fsck@sdb1.service loaded inactive dead  File System Check
auditd.service    not-found inactive dead    auditd.service
● ufw.service     loaded    active   exited  Firewall
`
	got := parseSystemd(files, units)
	want := map[string]snapshot.Item{
		"nginx.service":      {"enabled": "enabled", "state": "running"},
		"apt-daily.service":  {"enabled": "static", "state": "stopped"},
		"ssh.service":        {"enabled": "disabled", "state": "failed"},
		"evil.service":       {"enabled": "masked", "state": "stopped"},
		"getty@.service":     {"enabled": "enabled", "state": "stopped"},
		"getty@tty1.service": {"state": "running"},
		"ufw.service":        {"state": "running"},
	}
	if len(got) != len(want) {
		t.Fatalf("got %d units %v, want %d", len(got), got, len(want))
	}
	for k, w := range want {
		for f, v := range w {
			if got[k][f] != v {
				t.Errorf("%s.%s = %q, want %q", k, f, got[k][f], v)
			}
		}
	}
}

func argvOf(steps []Step) []string {
	var out []string
	for _, s := range steps {
		out = append(out, string(s.Risk)+": "+s.Command())
	}
	return out
}

func TestSystemdRestore(t *testing.T) {
	changes := []snapshot.Change{
		{Section: "systemd", Key: "nginx.service", Kind: snapshot.Changed,
			Before: snapshot.Item{"enabled": "enabled", "state": "running"},
			After:  snapshot.Item{"enabled": "masked", "state": "stopped"}},
		{Section: "systemd", Key: "miner.service", Kind: snapshot.Added,
			After: snapshot.Item{"enabled": "enabled", "state": "running"}},
		{Section: "systemd", Key: "x;rm -rf /.service", Kind: snapshot.Removed,
			Before: snapshot.Item{"enabled": "enabled", "state": "running"}},
	}
	steps := systemd{}.Restore(changes, nil)
	for _, s := range steps {
		if s.Argv != nil && s.Argv[len(s.Argv)-1] == "x;rm -rf /.service" {
			t.Error("a hostile unit name reached a command")
		}
	}
	got := strings.Join(argvOf(steps), "\n")
	for _, want := range []string{
		"safe: systemctl unmask -- nginx.service",
		"safe: systemctl enable -- nginx.service",
		"safe: systemctl restart -- nginx.service",
		"review: systemctl disable --now -- miner.service",
		"manual: ",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
}

const inspectJSON = `[{
  "Name": "/web",
  "Config": {"Image": "nginx:1.27", "Env": ["PATH=/usr/bin", "API_TOKEN=tok-123"],
    "Cmd": ["nginx", "-g", "daemon off;"], "Entrypoint": ["/docker-entrypoint.sh"],
    "Labels": {}},
  "State": {"Status": "running"},
  "HostConfig": {"RestartPolicy": {"Name": "unless-stopped"}, "NetworkMode": "bridge",
    "PortBindings": {"80/tcp": [{"HostIp": "", "HostPort": "8080"}], "443/tcp": [{"HostIp": "::", "HostPort": "8443"}]}},
  "Mounts": [{"Type": "volume", "Name": "webdata", "Source": "/var/lib/docker/volumes/webdata/_data", "Destination": "/data", "RW": true},
             {"Type": "bind", "Source": "/etc/nginx", "Destination": "/etc/nginx", "RW": false}]
}, {
  "Name": "/shop-db-1",
  "Config": {"Image": "postgres:16", "Env": ["POSTGRES_PASSWORD=pw"], "Labels": {
    "com.docker.compose.project": "shop", "com.docker.compose.service": "db",
    "com.docker.compose.project.working_dir": "/srv/shop",
    "com.docker.compose.project.config_files": "/srv/shop/compose.yaml"}},
  "State": {"Status": "exited"},
  "HostConfig": {"RestartPolicy": {"Name": "no"}, "NetworkMode": "shop_default"},
  "Mounts": []
}]`

func TestDockerRecreate(t *testing.T) {
	items, err := parseDocker([]byte(inspectJSON))
	if err != nil {
		t.Fatal(err)
	}
	web := items["web"]
	if web["state"] != "running" || web["port.80/tcp"] != ":8080" || web["mount./data"] != "volume:webdata:rw" {
		t.Fatalf("unexpected item: %v", web)
	}
	if items["shop-db-1"]["state"] != "stopped" || items["shop-db-1"]["restart"] != "" {
		t.Fatalf("unexpected compose item: %v", items["shop-db-1"])
	}
	steps := docker{}.Restore([]snapshot.Change{
		{Section: "docker", Key: "web", Kind: snapshot.Removed, Before: web},
		{Section: "docker", Key: "shop-db-1", Kind: snapshot.Removed, Before: items["shop-db-1"]},
	}, nil)
	if len(steps) != 2 {
		t.Fatalf("want 2 steps, got %v", argvOf(steps))
	}
	run := steps[0]
	cmd := run.Command()
	for _, want := range []string{"docker run -d --name web", "--restart unless-stopped", "-p 8080:80/tcp",
		"-p '[::]:8443:443/tcp'", "-v webdata:/data", "-v /etc/nginx:/etc/nginx:ro",
		"--entrypoint /docker-entrypoint.sh", "nginx:1.27 nginx -g 'daemon off;'", "values hidden"} {
		if !strings.Contains(cmd, want) {
			t.Errorf("docker run missing %q:\n%s", want, cmd)
		}
	}
	if strings.Contains(cmd, "tok-123") || strings.Contains(strings.Join(run.Argv, " "), "tok-123") {
		t.Error("a secret reached the command line")
	}
	if !strings.Contains(strings.Join(run.EnvFile, "\n"), "API_TOKEN=tok-123") {
		t.Error("the env file must carry the secret")
	}
	compose := steps[1].Command()
	if compose != "(cd /srv/shop && docker compose -p shop -f /srv/shop/compose.yaml up -d --no-deps -- db)" {
		t.Errorf("compose step = %s", compose)
	}
}

func TestDockerStateOnly(t *testing.T) {
	steps := docker{}.Restore([]snapshot.Change{{Section: "docker", Key: "web", Kind: snapshot.Changed,
		Before: snapshot.Item{"image": "nginx", "state": "running"}, After: snapshot.Item{"image": "nginx", "state": "stopped"}}}, nil)
	if len(steps) != 1 || steps[0].Command() != "docker start -- web" || steps[0].Risk != Safe {
		t.Fatalf("got %v", argvOf(steps))
	}
}

func TestParseMountinfo(t *testing.T) {
	data := `22 1 8:1 / / rw,relatime shared:1 - ext4 /dev/sda1 rw
23 22 0:5 / /proc rw,nosuid shared:2 - proc proc rw
40 22 7:0 / /mnt/my\040data rw,relatime shared:9 - ext4 /dev/loop0 rw
41 22 0:40 / /var/lib/docker/overlay2/abc/merged rw - overlay overlay rw
42 22 8:2 /exports /srv/share rw - xfs /dev/sdb1 rw
43 22 0:41 / /tmp rw - tmpfs tmpfs rw
`
	got := parseMountinfo(data)
	if len(got) != 3 {
		t.Fatalf("want 3 real mounts, got %v", got)
	}
	if got["/mnt/my data"]["source"] != "/dev/loop0" {
		t.Errorf("escaped mount point not decoded: %v", got)
	}
	steps := mounts{}.Restore([]snapshot.Change{
		{Key: "/mnt/my data", Kind: snapshot.Removed, Before: got["/mnt/my data"]},
		{Key: "/srv/share", Kind: snapshot.Removed, Before: got["/srv/share"]},
		{Key: "/mnt/a", Kind: snapshot.Added}, {Key: "/mnt/a/b", Kind: snapshot.Added},
	}, nil)
	got2 := argvOf(steps)
	want := []string{
		"review: umount -- /mnt/a/b", "review: umount -- /mnt/a",
		"review: mount -t ext4 -o rw,relatime -- /dev/loop0 '/mnt/my data'",
		"manual: ",
	}
	for i, w := range want {
		if i >= len(got2) || !strings.HasPrefix(got2[i], w) {
			t.Fatalf("step %d: got %v, want prefix %q", i, got2, w)
		}
	}
}

func TestParseProcNet(t *testing.T) {
	v4 := `  sl  local_address rem_address   st
   0: 0100007F:0016 00000000:0000 0A 0
   1: 00000000:1F90 00000000:0000 0A 0
   2: 00000000:9C40 00000000:0000 0A 0
   3: 0100007F:0050 0100007F:A000 01 0
`
	v6 := `  sl  local_address rem_address st
   0: 00000000000000000000000000000000:01BB 00000000000000000000000000000000:0000 0A 0
`
	got := parseProcNet(v4, "tcp")
	for k, v := range parseProcNet(v6, "tcp6") {
		got[k] = v
	}
	for _, want := range []string{"tcp/127.0.0.1:22", "tcp/0.0.0.0:8080", "tcp6/[::]:443"} {
		if got[want] == nil {
			t.Errorf("missing %s in %v", want, got)
		}
	}
	if len(got) != 3 {
		t.Errorf("ephemeral or non-listening ports leaked in: %v", got)
	}
}

func TestPackages(t *testing.T) {
	got := parsePackages("ii \tnginx\t1.24.0-2\nrc \told\t1.0\nii \tlibc6:amd64\t2.39-0ubuntu8\n", "apt")
	if len(got) != 2 || got["libc6:amd64"]["version"] != "2.39-0ubuntu8" {
		t.Fatalf("got %v", got)
	}
	steps := packages{}.Restore([]snapshot.Change{
		{Key: "nginx", Kind: snapshot.Removed, Before: got["nginx"]},
		{Key: "xmrig", Kind: snapshot.Added, After: snapshot.Item{"version": "6.0", "manager": "apt"}},
		{Key: "-oops", Kind: snapshot.Removed, Before: snapshot.Item{"version": "1", "manager": "apt"}},
	}, nil)
	want := []string{
		"review: apt-get install -y --allow-downgrades nginx=1.24.0-2",
		"review: apt-get remove -y xmrig",
		"manual: ",
	}
	got2 := argvOf(steps)
	for i, w := range want {
		if i >= len(got2) || !strings.HasPrefix(got2[i], w) {
			t.Fatalf("got %v, want %v", got2, want)
		}
	}
	dnf := packages{}.Restore([]snapshot.Change{{Key: "httpd.x86_64", Kind: snapshot.Changed,
		Before: snapshot.Item{"version": "2.4.62-1.el9", "manager": "dnf"}}}, nil)
	if c := dnf[0].Command(); c != "dnf install -y httpd-2.4.62-1.el9.x86_64" {
		t.Errorf("dnf step = %s", c)
	}
}

func TestLoopMountRestoreUsesImageFile(t *testing.T) {
	steps := mounts{}.Restore([]snapshot.Change{{Key: "/mnt/img", Kind: snapshot.Removed, Before: snapshot.Item{
		"source": "/dev/loop3", "fstype": "ext4", "options": "rw,relatime", "root": "/", "backing_file": "/srv/disk.img"}}}, nil)
	if c := steps[0].Command(); c != "mount -t ext4 -o rw,relatime,loop -- /srv/disk.img /mnt/img" {
		t.Fatalf("loop mount step = %s", c)
	}
}
