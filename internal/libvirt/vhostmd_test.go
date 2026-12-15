package libvirt_test

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"testing"
	"time"

	"github.com/virtmm/svmm-agent/internal/libvirt"
	lv "libvirt.org/go/libvirt"
)

// conf is the shape of the vhostmd.conf of vhostmd 1.2 as SUSE ships it (read on openSUSE Leap
// 16.1): a DOCTYPE, the disk transport on, the virtio one commented out.
func conf(transports, channel string) string {
	return `<?xml version="1.0" ?>
<!DOCTYPE vhostmd SYSTEM "vhostmd.dtd">
<!-- <transport>virtio</transport> in a comment at the top does not count -->
  <vhostmd>
    <globals>
      <disk><name>host-metrics-disk</name><path>/dev/shm/vhostmd0</path></disk>
      <virtio>` + channel + `<max_channels>1024</max_channels></virtio>
      <update_period>5</update_period>
` + transports + `
    </globals>
    <metrics></metrics>
  </vhostmd>
`
}

type dirInfo struct{ fs.FileInfo }

func (dirInfo) IsDir() bool        { return true }
func (dirInfo) Name() string       { return "d" }
func (dirInfo) Size() int64        { return 0 }
func (dirInfo) Mode() fs.FileMode  { return fs.ModeDir }
func (dirInfo) ModTime() time.Time { return time.Time{} }
func (dirInfo) Sys() any           { return nil }

func vhostmdHV(t *testing.T, uri string, tools map[string]string, fileset map[string]string, dirs []string, state string) *libvirt.Hypervisor {
	t.Helper()
	hv := libvirt.New(uri, func(string) (libvirt.Conn, error) {
		return &fakeConn{dom: fakeDomain{uuid: "vm-1", name: "linux-vm", state: lv.DOMAIN_RUNNING}}, nil
	})
	hv.SetToolFinder(func(n string) (string, error) {
		if p, ok := tools[n]; ok {
			return p, nil
		}
		return "", errors.New("not found")
	})
	hv.SetToolRunner(func(path string, args ...string) ([]byte, error) {
		if path == "/usr/bin/systemctl" && len(args) == 2 && args[0] == "is-active" && args[1] == "vhostmd" {
			// A service that is not running prints its state and exits non-zero.
			if state != "active" {
				return []byte(state + "\n"), errors.New("exit status 3")
			}
			return []byte("active\n"), nil
		}
		return nil, errors.New("unexpected " + path)
	})
	hv.SetFileReader(files(fileset))
	hv.SetStat(func(p string) (os.FileInfo, error) {
		for _, d := range dirs {
			if d == p {
				return dirInfo{}, nil
			}
		}
		return nil, os.ErrNotExist
	})
	return hv
}

func TestVhostmdReport(t *testing.T) {
	tools := map[string]string{"vhostmd": "/usr/sbin/vhostmd", "systemctl": "/usr/bin/systemctl"}
	disk := `<transport>vbd</transport>
      <!-- <transport>virtio</transport> -->`
	both := `<transport>vbd</transport>
      <transport>virtio</transport>`
	run := "<channel_path>/var/run/libvirt/qemu/channel</channel_path>"
	dirs := []string{"/run/libvirt/qemu/channel"}

	cases := []struct {
		name  string
		hv    *libvirt.Hypervisor
		want  [5]any // installed, active, virtio, channel_path, libvirt dir
		unset bool
	}{
		{"as SUSE ships it, stopped", vhostmdHV(t, "qemu:///system", tools, map[string]string{"/etc/vhostmd/vhostmd.conf": conf(disk, run)}, dirs, "inactive"),
			[5]any{true, false, false, "/var/run/libvirt/qemu/channel", "/run/libvirt/qemu/channel"}, false},
		{"set up and running", vhostmdHV(t, "qemu:///system", tools, map[string]string{"/etc/vhostmd/vhostmd.conf": conf(both, run)}, dirs, "active"),
			[5]any{true, true, true, "/var/run/libvirt/qemu/channel", "/run/libvirt/qemu/channel"}, false},
		{"no channel_path in the file: vhostmd's default; the old directory", vhostmdHV(t, "qemu:///system", tools, map[string]string{"/etc/vhostmd/vhostmd.conf": conf(both, "")}, []string{"/var/lib/libvirt/qemu/channel/target"}, "active"),
			[5]any{true, true, true, "/var/lib/libvirt/qemu/channel/target", "/var/lib/libvirt/qemu/channel/target"}, false},
		{"no file, no directory", vhostmdHV(t, "qemu:///system", tools, nil, nil, "active"),
			[5]any{true, true, false, "/var/lib/libvirt/qemu/channel/target", ""}, false},
		{"not installed", vhostmdHV(t, "qemu:///system", map[string]string{"systemctl": "/usr/bin/systemctl"}, map[string]string{"/etc/vhostmd/vhostmd.conf": conf(both, run)}, dirs, "active"),
			[5]any{false, false, false, "/var/lib/libvirt/qemu/channel/target", ""}, false},
		{"no systemctl: not known to be running", vhostmdHV(t, "qemu:///system", map[string]string{"vhostmd": "/usr/sbin/vhostmd"}, map[string]string{"/etc/vhostmd/vhostmd.conf": conf(both, run)}, dirs, "active"),
			[5]any{true, false, true, "/var/run/libvirt/qemu/channel", "/run/libvirt/qemu/channel"}, false},
		{"a file that is not XML", vhostmdHV(t, "qemu:///system", tools, map[string]string{"/etc/vhostmd/vhostmd.conf": "garbage <"}, dirs, "active"),
			[5]any{true, true, false, "/var/lib/libvirt/qemu/channel/target", "/run/libvirt/qemu/channel"}, false},
		{"a session connection reports nothing", vhostmdHV(t, "qemu:///session", tools, nil, dirs, "active"), [5]any{}, true},
	}
	for _, c := range cases {
		reg, err := c.hv.Registration(context.Background())
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		v := reg.GetCapabilities().GetVhostmd()
		if c.unset {
			if v != nil {
				t.Errorf("%s: %v", c.name, v)
			}
			continue
		}
		got := [5]any{v.GetInstalled(), v.GetActive(), v.GetVirtioTransport(), v.GetChannelPath(), v.GetLibvirtChannelDir()}
		if got != c.want {
			t.Errorf("%s:\n got %v\nwant %v", c.name, got, c.want)
		}
	}
}
