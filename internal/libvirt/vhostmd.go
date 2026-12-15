package libvirt

import (
	"encoding/xml"
	"strings"

	agentv1 "github.com/virtmm/svmm-proto/gen/go/svmm/agent/v1"
)

const (
	vhostmdConf = "/etc/vhostmd/vhostmd.conf"
	// vhostmdDefaultChannelPath is where vhostmd looks for the VMs' channel sockets when its
	// configuration does not say: where libvirt made them before version 7 or so.
	vhostmdDefaultChannelPath = "/var/lib/libvirt/qemu/channel/target"
)

// libvirtChannelDirs are the places libvirt makes the channel sockets of VMs, newest layout
// first (a system libvirt of the last years uses /run).
var libvirtChannelDirs = []string{"/run/libvirt/qemu/channel", "/var/lib/libvirt/qemu/channel/target"}

// vhostmd reports the virtual host metrics daemon of the host: installed, running, whether its
// configuration has the virtio transport on and whether it looks where libvirt puts the sockets.
// vhostmd only serves a system libvirt, so a session connection reports nothing.
func (h *Hypervisor) vhostmd() *agentv1.Vhostmd {
	if strings.Contains(h.uri, "/session") {
		return nil
	}
	out := &agentv1.Vhostmd{ChannelPath: vhostmdDefaultChannelPath}
	if _, err := h.findTool("vhostmd"); err != nil {
		return out
	}
	out.Installed = true

	if b, err := h.readFile(vhostmdConf); err == nil {
		out.VirtioTransport, out.ChannelPath = parseVhostmdConf(b)
	}
	if path, err := h.findTool("systemctl"); err == nil {
		// `is-active` exits non-zero for a service that is not running and still prints its state.
		state, _ := h.runTool(path, "is-active", "vhostmd")
		out.Active = strings.TrimSpace(string(state)) == "active"
	}
	for _, dir := range libvirtChannelDirs {
		if st, err := h.statFile(dir); err == nil && st.IsDir() {
			out.LibvirtChannelDir = dir
			break
		}
	}
	return out
}

// parseVhostmdConf reads vhostmd.conf: whether a (not commented out) virtio transport is set and
// the channel path, vhostmd's own default when the file has none.
func parseVhostmdConf(b []byte) (virtio bool, channelPath string) {
	var doc struct {
		Transports  []string `xml:"globals>transport"`
		ChannelPath string   `xml:"globals>virtio>channel_path"`
	}
	channelPath = vhostmdDefaultChannelPath
	// The file starts with a DOCTYPE naming a DTD, which encoding/xml skips; comments are skipped
	// too, which is what makes a commented transport count as off.
	if err := xml.Unmarshal(b, &doc); err != nil {
		return false, channelPath
	}
	for _, t := range doc.Transports {
		if strings.TrimSpace(t) == "virtio" {
			virtio = true
		}
	}
	if p := strings.TrimSpace(doc.ChannelPath); p != "" {
		channelPath = p
	}
	return virtio, channelPath
}
