package domainxml_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/virtmm/svmm-agent/internal/domainxml"
	agentv1 "github.com/virtmm/svmm-proto/gen/go/svmm/agent/v1"
)

func TestBuildPool(t *testing.T) {
	x, err := domainxml.BuildPool(&agentv1.CreatePoolCommand{Name: "p", Type: agentv1.CreatePoolCommand_TYPE_DIR, TargetPath: "/srv/p"})
	if err != nil || !strings.Contains(x, `type="dir"`) {
		t.Fatalf("dir = %q %v", x, err)
	}
	if _, err := domainxml.BuildPool(nil); !errors.Is(err, domainxml.ErrInvalidSpec) {
		t.Fatalf("nil = %v", err)
	}
}

func TestInPool(t *testing.T) {
	for path, want := range map[string]bool{"/srv/p/a.img": true, "/srv/p": false, "/srv/pp/a.img": false, "": false} {
		if got := domainxml.InPool("/srv/p/", path); got != want {
			t.Errorf("%q = %v", path, got)
		}
	}
	if domainxml.InPool("", "/a") {
		t.Fatal("empty target matches")
	}
}

func TestInterfaceHelpers(t *testing.T) {
	if m, err := domainxml.NormalizeMAC(" 52:54:00:AA:BB:CC "); err != nil || m != "52:54:00:aa:bb:cc" {
		t.Fatalf("normalize = %q %v", m, err)
	}
	for _, bad := range []string{"", "x", "01:00:5e:00:00:01", "52:54:00:aa:bb"} {
		if _, err := domainxml.NormalizeMAC(bad); !errors.Is(err, domainxml.ErrInvalidSpec) {
			t.Errorf("%q = %v", bad, err)
		}
	}
	mac := domainxml.RandomMAC()
	if _, err := domainxml.NormalizeMAC(mac); err != nil || !strings.HasPrefix(mac, "52:54:00:") {
		t.Fatalf("random = %q %v", mac, err)
	}
	if _, err := domainxml.BuildInterface(domainxml.Interface{Type: "user", MAC: mac, Model: "bad model"}); !errors.Is(err, domainxml.ErrInvalidSpec) {
		t.Fatalf("model = %v", err)
	}
}

func TestBuildPoolNFSVersionAndPermissions(t *testing.T) {
	nfs := func(edit func(*agentv1.CreatePoolCommand)) *agentv1.CreatePoolCommand {
		c := &agentv1.CreatePoolCommand{
			Name: "nas", Type: agentv1.CreatePoolCommand_TYPE_NETFS, TargetPath: "/mnt/nas",
			SourceHost: "nas.lan", SourceDir: "/export",
		}
		edit(c)
		return c
	}
	x, err := domainxml.BuildPool(nfs(func(c *agentv1.CreatePoolCommand) {
		c.NfsVersion, c.Owner, c.Group, c.Mode = 3, "107", "107", "0770"
	}))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`<protocol ver="3">`, "<owner>107</owner>", "<group>107</group>", "<mode>0770</mode>"} {
		if !strings.Contains(x, want) {
			t.Errorf("missing %s in %s", want, x)
		}
	}
	plain, _ := domainxml.BuildPool(nfs(func(*agentv1.CreatePoolCommand) {}))
	if strings.Contains(plain, "protocol") || strings.Contains(plain, "permissions") {
		t.Errorf("defaults must add nothing: %s", plain)
	}
	for name, edit := range map[string]func(*agentv1.CreatePoolCommand){
		"version 5":   func(c *agentv1.CreatePoolCommand) { c.NfsVersion = 5 },
		"owner name":  func(c *agentv1.CreatePoolCommand) { c.Owner = "qemu" },
		"group":       func(c *agentv1.CreatePoolCommand) { c.Group = "-1" },
		"mode":        func(c *agentv1.CreatePoolCommand) { c.Mode = "rwx" },
		"mode digits": func(c *agentv1.CreatePoolCommand) { c.Mode = "0789" },
	} {
		if _, err := domainxml.BuildPool(nfs(edit)); !errors.Is(err, domainxml.ErrInvalidSpec) {
			t.Errorf("%s: %v", name, err)
		}
	}
	dir := &agentv1.CreatePoolCommand{Name: "d", Type: agentv1.CreatePoolCommand_TYPE_DIR, TargetPath: "/srv/d", NfsVersion: 3}
	if _, err := domainxml.BuildPool(dir); !errors.Is(err, domainxml.ErrInvalidSpec) {
		t.Errorf("a directory pool has no NFS version: %v", err)
	}
	dir.NfsVersion, dir.Mode = 0, "0755"
	if x, err := domainxml.BuildPool(dir); err != nil || !strings.Contains(x, "<mode>0755</mode>") {
		t.Errorf("directory permissions: %s %v", x, err)
	}
}
