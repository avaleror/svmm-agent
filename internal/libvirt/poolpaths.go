package libvirt

import (
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"strings"
	"syscall"

	"github.com/virtmm/svmm-agent/internal/domainxml"
	"github.com/virtmm/svmm-agent/internal/imagecheck"
)

// VolumeRef is a pool volume found by path. Backing is the path of its backing file
// (qcow2 overlays), empty when it has none.
type VolumeRef struct{ Pool, Path, Backing string }

// maxBackingChain bounds how many backing files are followed, so a loop cannot hang the agent.
const maxBackingChain = 16

// checkPoolPath refuses a path that is not a volume of an active storage pool, that is a link out
// of its pool (see volumeInPool), or whose backing chain or qcow2 external data files leave the
// pools. Host files reach a VM only as pool volumes (#5). The chain is read from each image's
// header by qemu-img, as QEMU reads it: libvirt does not probe block volumes (LVM, disk, iSCSI
// pools) and its metadata can be stale. A backing file libvirt names is checked too.
func (h *Hypervisor) checkPoolPath(c Conn, path string) error {
	run, err := h.qemuImgRunner()
	if err != nil {
		return err
	}
	type link struct {
		path, what string
		data       bool // an external data file: opened as raw data, it links to nothing
	}
	todo := []link{{path: path}}
	seen := map[string]bool{}
	for len(todo) > 0 {
		l := todo[0]
		todo = todo[1:]
		if seen[l.path] {
			continue
		}
		if len(seen) >= maxBackingChain {
			return fmt.Errorf("%w: the backing chain of %s is longer than %d files", domainxml.ErrInvalidSpec, path, maxBackingChain)
		}
		seen[l.path] = true
		v, err := c.VolumeAt(l.path)
		if err != nil {
			return notInPool(c, err, l.path, l.what)
		}
		// libvirt lists a link as a volume, whatever it leads to.
		if err := volumeInPool(c, v.Pool, l.path); err != nil {
			return err
		}
		if l.data {
			continue
		}
		backing, data, err := imagecheck.Links(run, l.path)
		if err != nil {
			return fmt.Errorf("cannot check the backing and data files of %s: %w", l.path, err)
		}
		if data != "" {
			todo = append(todo, link{path: data, what: ", the external data file of " + l.path + ",", data: true})
		}
		backings := []string{backing}
		if v.Backing != backing {
			backings = append(backings, v.Backing)
		}
		for _, b := range backings {
			if b == "" {
				continue
			}
			if seen[b] {
				return fmt.Errorf("%w: the backing chain of %s loops", domainxml.ErrInvalidSpec, path)
			}
			todo = append(todo, link{path: b, what: ", the backing file of " + l.path + ","})
		}
	}
	return nil
}

// notInPool is the refusal for a path that err says no active pool holds; what says how
// the path was reached (empty for the path given).
func notInPool(c Conn, err error, path, what string) error {
	if !isNoStorage(err) {
		return err
	}
	return fmt.Errorf("%w: %s%s is not a volume of a storage pool (%s): copy it into a pool (or refresh it) first",
		domainxml.ErrInvalidSpec, path, what, activePools(c))
}

// qemuImgRunner runs qemu-img, which reads the image headers libvirt does not show.
func (h *Hypervisor) qemuImgRunner() (imagecheck.Runner, error) {
	qemuImg, err := h.findTool("qemu-img")
	if err != nil {
		return nil, fmt.Errorf("qemu-img is needed to check the images a VM opens: %w", err)
	}
	return h.imageRunner(qemuImg), nil
}

// imageRunner runs the qemu-img at path for the image checks.
func (h *Hypervisor) imageRunner(path string) imagecheck.Runner {
	return func(as *syscall.Credential, args ...string) ([]byte, error) { return h.runToolAs(as, path, args...) }
}

// activePools names the active storage pools, for a refusal.
func activePools(c Conn) string {
	pools, err := c.ListStoragePools()
	if err != nil {
		return "the active pools are unknown"
	}
	var names []string
	for _, p := range pools {
		if p.Active {
			names = append(names, p.Name)
		}
	}
	if len(names) == 0 {
		return "no storage pool is active"
	}
	return "active pools: " + strings.Join(names, ", ")
}

// xmlStore is a <disk>, a <backingStore> inside one, or the <dataStore> of a <source>.
type xmlStore struct {
	Type   string `xml:"type,attr"`
	Source *struct {
		File   string    `xml:"file,attr"`
		Dev    string    `xml:"dev,attr"`
		Pool   string    `xml:"pool,attr"`
		Volume string    `xml:"volume,attr"`
		Data   *xmlStore `xml:"dataStore"`
	} `xml:"source"`
	Backing *xmlStore `xml:"backingStore"`
}

// checkDomainDisks checks the sources of every <disk> of a domain XML, and the backing
// and data stores written inside them: file and block sources must be pool volumes, a volume
// disk's image is checked like one, network disks pass, any other type is refused.
func (h *Hypervisor) checkDomainDisks(c Conn, domXML string) error {
	if err := strictDisks(domXML); err != nil {
		return err
	}
	var doc struct {
		Disks []xmlStore `xml:"devices>disk"`
	}
	if err := xml.Unmarshal([]byte(domXML), &doc); err != nil {
		return fmt.Errorf("%w: %v", domainxml.ErrInvalidSpec, err)
	}
	for i := range doc.Disks {
		depth := 0
		for s := &doc.Disks[i]; s != nil; s = s.Backing {
			if depth++; depth > maxBackingChain {
				return fmt.Errorf("%w: a disk has more than %d backing stores", domainxml.ErrInvalidSpec, maxBackingChain)
			}
			if err := h.checkStore(c, s, 0); err != nil {
				return err
			}
		}
	}
	return nil
}

// checkStore checks one store and the data store of its source; depth bounds how deep
// data stores nest.
func (h *Hypervisor) checkStore(c Conn, s *xmlStore, depth int) error {
	if depth > maxBackingChain {
		return fmt.Errorf("%w: data stores nest more than %d deep", domainxml.ErrInvalidSpec, maxBackingChain)
	}
	path := ""
	switch s.Type {
	case "network":
	case "volume":
		// The volume is in a pool, but its header can still name a backing or data file
		// anywhere (a guest can write a qcow2 header into a raw LV): check its image too.
		if s.Source != nil && s.Source.Pool != "" {
			p, err := volumePath(c, s.Source.Pool, s.Source.Volume)
			if err != nil {
				return err
			}
			path = p
		}
	case "", "file":
		if s.Source != nil {
			path = s.Source.File
		}
	case "block":
		if s.Source != nil {
			path = s.Source.Dev
		}
	default:
		return fmt.Errorf("%w: a disk of type %q is not allowed: use a volume of a storage pool", domainxml.ErrInvalidSpec, s.Type)
	}
	if path != "" {
		if err := h.checkPoolPath(c, path); err != nil {
			return err
		}
	}
	// libvirt (10.10 and later) reads a qcow2 external data file from <source><dataStore>,
	// whatever the store's type.
	if s.Source != nil && s.Source.Data != nil {
		return h.checkStore(c, s.Source.Data, depth+1)
	}
	return nil
}

// strictDisks refuses disk XML that encoding/xml and libvirt would read differently: libvirt
// takes the first <source> or <backingStore> and the first attribute of a name, ignoring
// namespaces, where encoding/xml keeps the last. So under domain>devices>disk, a <disk>,
// <backingStore>, <source> or <dataStore> may not be namespaced, carry a namespaced or repeated
// attribute; a <disk>, <backingStore> or <dataStore> may hold at most one <source> and one
// <backingStore>, and a <source> at most one <dataStore>.
func strictDisks(domXML string) error {
	type frame struct {
		name     string
		children map[string]int
	}
	watched := func(n string) bool {
		return n == "disk" || n == "backingStore" || n == "source" || n == "dataStore"
	}
	var stack []frame
	inDisk := func() bool { return len(stack) >= 3 && stack[1].name == "devices" && stack[2].name == "disk" }
	dec := xml.NewDecoder(strings.NewReader(domXML))
	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("%w: %v", domainxml.ErrInvalidSpec, err)
		}
		switch t := tok.(type) {
		case xml.StartElement:
			stack = append(stack, frame{name: t.Name.Local, children: map[string]int{}})
			if !inDisk() || !watched(t.Name.Local) {
				continue
			}
			if t.Name.Space != "" {
				return fmt.Errorf("%w: a namespaced <%s> in a disk is not allowed", domainxml.ErrInvalidSpec, t.Name.Local)
			}
			seen := map[string]bool{}
			for _, a := range t.Attr {
				if a.Name.Space != "" || seen[a.Name.Local] {
					return fmt.Errorf("%w: <%s> in a disk has a namespaced or repeated attribute %q", domainxml.ErrInvalidSpec, t.Name.Local, a.Name.Local)
				}
				seen[a.Name.Local] = true
			}
			parent := stack[len(stack)-2]
			store := parent.name == "disk" || parent.name == "backingStore" || parent.name == "dataStore"
			if len(stack) > 3 && ((store && t.Name.Local != "disk") || (parent.name == "source" && t.Name.Local == "dataStore")) {
				if parent.children[t.Name.Local]++; parent.children[t.Name.Local] > 1 {
					return fmt.Errorf("%w: a <%s> has more than one <%s>", domainxml.ErrInvalidSpec, parent.name, t.Name.Local)
				}
			}
		case xml.EndElement:
			stack = stack[:len(stack)-1]
		}
	}
}

// volumePath is the path of the volume name of pool, for a <disk type="volume">.
func volumePath(c Conn, pool, name string) (string, error) {
	vols, _, err := c.ListVolumes(pool, 0)
	if err != nil {
		if isNoStorage(err) {
			return "", fmt.Errorf("%w: there is no storage pool %q", domainxml.ErrInvalidSpec, pool)
		}
		return "", err
	}
	for _, v := range vols {
		if v.Name == name {
			return v.Path, nil
		}
	}
	return "", fmt.Errorf("%w: the pool %s has no volume %q", domainxml.ErrInvalidSpec, pool, name)
}
