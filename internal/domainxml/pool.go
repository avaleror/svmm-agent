package domainxml

import (
	"regexp"
	"strconv"
	"strings"

	agentv1 "github.com/virtmm/svmm-proto/gen/go/svmm/agent/v1"
	"libvirt.org/go/libvirtxml"
)

// hostPattern is a host name or an IP address as the NFS server of a pool.
var hostPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9.:-]{0,252}$`)

// BuildPool returns the libvirt XML of the storage pool a create_pool command asks for:
// a directory, or an NFS export mounted at the target path. Failures wrap ErrInvalidSpec.
func BuildPool(cmd *agentv1.CreatePoolCommand) (string, error) {
	if cmd == nil || !namePattern.MatchString(cmd.GetName()) {
		return "", invalid("pool name must be 1-64 letters, digits, '.', '_' or '-', starting with a letter or digit")
	}
	if err := absolutePath("target path", cmd.GetTargetPath()); err != nil {
		return "", err
	}
	def := libvirtxml.StoragePool{
		Name:   cmd.GetName(),
		Target: &libvirtxml.StoragePoolTarget{Path: cmd.GetTargetPath()},
	}
	perms, err := poolPermissions(cmd)
	if err != nil {
		return "", err
	}
	def.Target.Permissions = perms
	switch cmd.GetType() {
	case agentv1.CreatePoolCommand_TYPE_DIR:
		if cmd.GetSourceHost() != "" || cmd.GetSourceDir() != "" {
			return "", invalid("a directory pool has no remote source")
		}
		if cmd.GetNfsVersion() != 0 {
			return "", invalid("only an NFS pool has a protocol version")
		}
		def.Type = "dir"
	case agentv1.CreatePoolCommand_TYPE_NETFS:
		if !hostPattern.MatchString(cmd.GetSourceHost()) {
			return "", invalid("an NFS pool needs the host name or address of the server")
		}
		if err := absolutePath("source directory", cmd.GetSourceDir()); err != nil {
			return "", err
		}
		def.Type = "netfs"
		def.Source = &libvirtxml.StoragePoolSource{
			Host:   []libvirtxml.StoragePoolSourceHost{{Name: cmd.GetSourceHost()}},
			Dir:    &libvirtxml.StoragePoolSourceDir{Path: cmd.GetSourceDir()},
			Format: &libvirtxml.StoragePoolSourceFormat{Type: "nfs"},
		}
		switch v := cmd.GetNfsVersion(); v {
		case 0:
		case 3, 4:
			def.Source.Protocol = &libvirtxml.StoragePoolSourceProtocol{Version: strconv.Itoa(int(v))}
		default:
			return "", invalid("the NFS protocol version must be 3 or 4")
		}
	default:
		return "", invalid("unknown pool type")
	}
	return def.Marshal()
}

// InPool reports whether path lies inside the pool directory target.
func InPool(target, path string) bool {
	target = strings.TrimRight(target, "/")
	return target != "" && strings.HasPrefix(path, target+"/")
}

var (
	idPattern   = regexp.MustCompile(`^[0-9]{1,10}$`)
	modePattern = regexp.MustCompile(`^0?[0-7]{3,4}$`)
)

// poolPermissions is the `<permissions>` of the pool's target directory, or nil when the command
// sets none. The owner and group are numeric ids, the mode an octal number.
func poolPermissions(cmd *agentv1.CreatePoolCommand) (*libvirtxml.StoragePoolTargetPermissions, error) {
	owner, group, mode := cmd.GetOwner(), cmd.GetGroup(), cmd.GetMode()
	if owner == "" && group == "" && mode == "" {
		return nil, nil
	}
	if (owner != "" && !idPattern.MatchString(owner)) || (group != "" && !idPattern.MatchString(group)) {
		return nil, invalid("the owner and group of a pool are numeric ids")
	}
	if mode != "" && !modePattern.MatchString(mode) {
		return nil, invalid("the mode of a pool is an octal number such as 0755")
	}
	return &libvirtxml.StoragePoolTargetPermissions{Owner: owner, Group: group, Mode: mode}, nil
}
