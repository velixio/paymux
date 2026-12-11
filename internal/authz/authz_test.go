package authz

import "testing"

func TestRoleMatrix(t *testing.T) {
	type row struct {
		action Action
		admin  bool
		oper   bool
		viewer bool
		dev    bool
	}
	rows := []row{
		{PaymentRead, true, true, true, true},
		{PaymentCreate, true, true, false, false},
		{PaymentCancel, true, true, false, false},
		{RefundRead, true, true, true, true},
		{RefundCreate, true, true, false, false},
		{DisputeManage, true, true, false, false},
		{WebhookReplay, true, true, false, true},
		{WebhookManage, true, false, false, true},
		{InvoiceReissue, true, true, false, false},
		{SettingsRead, true, true, true, true},
		{SettingsWrite, true, false, false, false},
		{AppCreate, true, false, false, false},
		{APIKeyCreate, true, false, false, false},
		{ProviderAccountManage, true, false, false, false},
		{UserManage, true, false, false, false},
		{AuditRead, true, false, false, false},
		{RoleManage, true, false, false, false},
		{PayoutCreate, true, false, false, false},
		{LogsRead, true, false, false, false},
		{SettingsAdmin, true, false, false, false},
		{SystemUpdate, true, false, false, false},
		{AgentConnect, true, true, false, false},
	}
	if len(rows) != len(AllActions) {
		t.Fatalf("matrix has %d rows for %d actions", len(rows), len(AllActions))
	}
	for _, r := range rows {
		for role, want := range map[Role]bool{RoleAdmin: r.admin, RoleOperator: r.oper, RoleViewer: r.viewer, RoleDeveloper: r.dev} {
			a := Actor{Kind: KindUser, ID: "usr_1", Role: role}
			if got := Can(a, r.action, Resource{}); got != want {
				t.Errorf("%s %s: got %v want %v", role, r.action, got, want)
			}
		}
	}
}

func TestUnknownActionAndRoleDenied(t *testing.T) {
	if Can(Actor{Kind: KindUser, Role: RoleAdmin}, Action("payment.explode"), Resource{}) {
		t.Error("unknown action allowed")
	}
	if Can(Actor{Kind: KindUser, Role: Role("root")}, PaymentRead, Resource{}) {
		t.Error("unknown role allowed")
	}
	if Can(Actor{}, PaymentRead, Resource{}) {
		t.Error("zero actor allowed")
	}
	if Can(Actor{Kind: KindSystem}, Action("payment.explode"), Resource{}) {
		t.Error("system actor must still be bound by the closed enum")
	}
}

func TestSystemActorAllowed(t *testing.T) {
	for _, a := range AllActions {
		if !Can(Actor{Kind: KindSystem}, a, Resource{AppID: "app_1"}) {
			t.Errorf("system denied %s", a)
		}
	}
}

func TestAPIKeyScopedToItsApp(t *testing.T) {
	key := Actor{Kind: KindAPIKey, ID: "key_1", AppID: "app_1", Mode: "test"}
	allowed := []Action{PaymentCreate, PaymentRead, PaymentCancel, RefundCreate, RefundRead, PayoutCreate} // payouts are gated by the explicit payouts:write scope
	for _, a := range AllActions {
		isAllowed := false
		for _, x := range allowed {
			isAllowed = isAllowed || x == a
		}
		if got := Can(key, a, Resource{AppID: "app_1", Mode: "test"}); got != isAllowed {
			t.Errorf("api key %s on own app: got %v want %v", a, got, isAllowed)
		}
		if Can(key, a, Resource{AppID: "app_2", Mode: "test"}) {
			t.Errorf("api key %s allowed on another app", a)
		}
		if Can(key, a, Resource{AppID: "app_1", Mode: "live"}) {
			t.Errorf("api key %s allowed across modes", a)
		}
	}
	if Can(key, PaymentRead, Resource{}) {
		t.Error("api key allowed on a resource with no app")
	}
	if Can(Actor{Kind: KindAPIKey, Mode: "test"}, PaymentRead, Resource{Mode: "test"}) {
		t.Error("api key without an app allowed")
	}
}

func TestUserOrgScoping(t *testing.T) {
	u := Actor{Kind: KindUser, Role: RoleAdmin, OrgID: "org_1"}
	if !Can(u, PaymentRead, Resource{OrgID: "org_1"}) {
		t.Error("same org denied")
	}
	if Can(u, PaymentRead, Resource{OrgID: "org_2"}) {
		t.Error("other org allowed")
	}
}

func TestScopedUserSeesOnlyItsApps(t *testing.T) {
	op := Actor{Kind: KindUser, ID: "u1", Role: RoleOperator, Scoped: true, Apps: []string{"app_a"}}
	if !Can(op, PaymentRead, Resource{AppID: "app_a"}) {
		t.Error("own app denied")
	}
	if Can(op, PaymentRead, Resource{AppID: "app_b"}) {
		t.Error("other app allowed")
	}
	if !Can(op, PaymentRead, Resource{}) {
		t.Error("no app: role should decide")
	}
	if Can(op, SettingsWrite, Resource{}) {
		t.Error("role still applies")
	}
	none := Actor{Kind: KindUser, Role: RoleOperator, Scoped: true}
	if Can(none, PaymentRead, Resource{AppID: "app_a"}) || none.SeesApp("app_a") {
		t.Error("empty scope sees an app")
	}
	if !op.SeesApp("app_a") || op.SeesApp("app_b") {
		t.Error("SeesApp wrong")
	}
	if !(Actor{Kind: KindUser, Role: RoleOperator}).SeesApp("x") {
		t.Error("unscoped should see all")
	}
}
