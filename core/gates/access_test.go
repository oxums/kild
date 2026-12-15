package gates

import (
	"strings"
	"testing"

	sourcev1 "github.com/lu2000luk/kild/gen/kild/source/v1"
)

func TestFromProtoSteps(t *testing.T) {
	inst := func(acc string, granted, suspended bool) *sourcev1.InstallationAccess {
		return &sourcev1.InstallationAccess{Id: acc, Account: acc, Granted: granted, Suspended: suspended, SettingsUrl: "https://github.test/settings/installations/" + acc}
	}
	base := func(app bool, ins ...*sourcev1.InstallationAccess) *sourcev1.ApprovalChecksAccess {
		return &sourcev1.ApprovalChecksAccess{Permission: "checks: write", AppName: "Kild", AppGranted: app,
			AppSettingsUrl: "https://github.test/settings/apps/kild/permissions", Installations: ins}
	}

	a := fromProto("g1", base(false, inst("acme", false, false)))
	if a.Ready || a.Pending != PendingApp || !strings.Contains(a.Help, "https://github.test/settings/apps/kild/permissions") ||
		!strings.Contains(a.Help, "acme at https://github.test/settings/installations/acme") || !strings.Contains(a.Help, "Read and write") {
		t.Errorf("app missing: %+v", a)
	}

	a = fromProto("g1", base(true, inst("acme", true, false), inst("octo", false, false), inst("gone", false, true)))
	if a.Ready || a.Pending != PendingInstallations || !strings.Contains(a.Help, "octo at") || strings.Contains(a.Help, "acme at") || strings.Contains(a.Help, "gone") {
		t.Errorf("one installation left (suspended ones do not count): %+v", a)
	}

	if a = fromProto("g1", base(true, inst("acme", true, false), inst("gone", false, true))); !a.Ready || a.Pending != "" || a.Help != "" {
		t.Errorf("all accepted: %+v", a)
	}

	if a = fromProto("g1", &sourcev1.ApprovalChecksAccess{Permission: "checks: write", Error: "GitHub is down"}); a.Ready || a.Pending != "" || a.Help != "" {
		t.Errorf("unknown is neither ready nor pending: %+v", a)
	}

	x, y := fromProto("g1", base(false)), fromProto("g1", base(false))
	y.CheckedAt = y.CheckedAt.Add(1e9)
	if !sameAccess(x, y) || sameAccess(x, fromProto("g1", base(true))) {
		t.Errorf("sameAccess must ignore the time and see grants")
	}
}
