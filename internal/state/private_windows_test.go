package state

import (
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/windows"
)

func TestWindowsPrivateState(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "private")
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if other, err := Open(dir); err == nil {
		other.Close()
		t.Fatal("concurrent lock")
	}
	id, err := s.Identity("https://panel", true)
	if err != nil {
		t.Fatal(err)
	}
	id.NodeID = "node"
	if err = s.Write("identity.json", id); err != nil {
		t.Fatal(err)
	}
	if ok, err := s.Registered(id.PanelURL); err != nil || !ok {
		t.Fatal("replace failed", err)
	}
	path := filepath.Join(dir, "identity.json")
	alias := filepath.Join(dir, "alias")
	if err = os.Link(path, alias); err != nil {
		t.Fatal(err)
	}
	if _, err = s.Identity(id.PanelURL, false); err == nil {
		t.Fatal("hardlink accepted")
	}
	if err = os.Remove(alias); err != nil {
		t.Fatal(err)
	}
	sd, err := windows.SecurityDescriptorFromString("D:P(A;;FA;;;WD)")
	if err != nil {
		t.Fatal(err)
	}
	acl, _, err := sd.DACL()
	if err != nil {
		t.Fatal(err)
	}
	if err = windows.SetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, nil, nil, acl, nil); err != nil {
		t.Fatal(err)
	}
	if _, err = s.Identity(id.PanelURL, false); err == nil {
		t.Fatal("world-readable file accepted")
	}
}
