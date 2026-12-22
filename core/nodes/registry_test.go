package nodes

import "testing"

// 15 of D353: the login for the image registry is one node's, changes with its certificate and ends with the node.
func TestRegistryLoginFollowsCertificate(t *testing.T) {
	r := newRig(t)
	m, cut := r.joined("berlin-1")
	other, _ := r.joined("berlin-2")
	id := m.id.NodeID
	first := r.s.RegistryPassword(id)
	works := func(user, password string) bool { _, ok := r.s.RegistryNode(user, password); return ok }
	if first == "" || !works(id, first) {
		t.Fatal("a node without a login")
	}
	if works(other.id.NodeID, first) || works(id, "") || works("", "") || works("nd_none", "") || r.s.RegistryPassword("nd_none") != "" {
		t.Error("a login that belongs to nobody works")
	}
	must(t, m.renew())
	cut2, err := m.connect(1)
	must(t, err)
	next := r.s.RegistryPassword(id)
	if next == first || !works(id, next) {
		t.Error("the login did not change with the certificate")
	}
	cut() // the last connection made with the old one
	eventually(t, "the old login ends", func() bool { return !works(id, first) })
	r.close()
	r.open()
	if r.s.RegistryPassword(id) != next {
		t.Error("a restart changed the login")
	}
	cut2()
	_, err = r.s.Remove(r.ctx, id, RemoveLeave)
	must(t, err)
	if works(id, next) {
		t.Error("a removed node still has a login")
	}
}
