package auth

import (
	"testing"

	"github.com/trungdlp/alertmanager-telegram-bot/internal/config"
)

func TestRBAC(t *testing.T) {
	cfg := &config.Config{
		RBAC: config.RBAC{Users: map[string]string{"1": "admin", "2": "operator", "3": "viewer"}, Chats: []int64{-50}},
		Alertmanagers: []config.Alertmanager{
			{Name: "prod", RBAC: &config.RBAC{Users: map[string]string{"2": "viewer", "4": "admin"}, Chats: []int64{-60}}},
			{Name: "dev"},
		},
		Destinations: []config.Destination{{Name: "d", ChatID: -70}},
	}
	r := New(cfg)
	cases := []struct {
		user int64
		inst string
		perm Permission
		want bool
	}{
		{1, "prod", PermExpire, true},
		{2, "dev", PermSilence, true},
		{2, "prod", PermSilence, false}, // instance override downgrades
		{2, "prod", PermView, true},
		{3, "dev", PermAck, false},
		{3, "dev", PermView, true},
		{4, "prod", PermExpire, true},
		{4, "dev", PermView, false},  // instance-only admin
		{99, "dev", PermView, false}, // default deny
		{2, "dev", PermExpire, false},
	}
	for _, c := range cases {
		if got := r.Can(c.user, c.inst, c.perm); got != c.want {
			t.Errorf("Can(%d,%s,%s) = %v", c.user, c.inst, c.perm, got)
		}
	}
	for chat, want := range map[int64]bool{-50: true, -60: true, -70: true, -80: false} {
		if r.ChatAllowed(chat, false) != want {
			t.Errorf("chat %d", chat)
		}
	}
	if !r.ChatAllowed(4, true) || r.ChatAllowed(99, true) || r.ChatAllowed(4, false) {
		t.Error("private chat rules")
	}
}
