// Package auth implements role-based access control for Telegram users.
package auth

import (
	"strconv"
	"sync"

	"github.com/trungdlp/alertmanager-telegram-bot/internal/config"
)

// Permission is an action a user may perform.
type Permission string

// Permissions.
const (
	PermView    Permission = "view"
	PermAck     Permission = "ack"
	PermSilence Permission = "silence"
	PermExpire  Permission = "expire"
)

var rolePerms = map[string]map[Permission]bool{
	config.RoleViewer:   {PermView: true},
	config.RoleOperator: {PermView: true, PermAck: true, PermSilence: true},
	config.RoleAdmin:    {PermView: true, PermAck: true, PermSilence: true, PermExpire: true},
}

// RBAC answers authorization questions. Roles are immutable after construction;
// the chat allowlist only grows when Telegram migrates an allowed group.
type RBAC struct {
	global    map[int64]string
	instances map[string]map[int64]string
	mu        sync.RWMutex
	chats     map[int64]bool
}

// MigrateChat allows the new ID of an allowed group upgraded to a supergroup.
func (r *RBAC) MigrateChat(from, to int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.chats[from] {
		r.chats[to] = true
	}
}

// New builds an RBAC from config. Destination chats are always allowed.
func New(cfg *config.Config) *RBAC {
	r := &RBAC{global: parseUsers(cfg.RBAC.Users), instances: map[string]map[int64]string{}, chats: map[int64]bool{}}
	for _, c := range cfg.RBAC.Chats {
		r.chats[c] = true
	}
	for _, d := range cfg.Destinations {
		r.chats[d.ChatID] = true
	}
	for _, am := range cfg.Alertmanagers {
		if am.RBAC == nil {
			continue
		}
		r.instances[am.Name] = parseUsers(am.RBAC.Users)
		for _, c := range am.RBAC.Chats {
			r.chats[c] = true
		}
	}
	return r
}

func parseUsers(m map[string]string) map[int64]string {
	out := map[int64]string{}
	for k, v := range m {
		if id, err := strconv.ParseInt(k, 10, 64); err == nil {
			out[id] = v
		}
	}
	return out
}

// Role returns the user's role for an instance ("" when none). An instance
// override replaces the global role for that user.
func (r *RBAC) Role(userID int64, instance string) string {
	if m, ok := r.instances[instance]; ok {
		if role, ok := m[userID]; ok {
			return role
		}
	}
	return r.global[userID]
}

// Can reports whether the user holds a permission on an instance.
func (r *RBAC) Can(userID int64, instance string, p Permission) bool {
	return rolePerms[r.Role(userID, instance)][p]
}

// KnownUser reports whether the user has any role anywhere.
func (r *RBAC) KnownUser(userID int64) bool {
	if r.global[userID] != "" {
		return true
	}
	for _, m := range r.instances {
		if m[userID] != "" {
			return true
		}
	}
	return false
}

// ChatAllowed reports whether the bot should act in a chat. Private chats are
// allowed for users that have a role (their ID equals the chat ID).
func (r *RBAC) ChatAllowed(chatID int64, private bool) bool {
	r.mu.RLock()
	allowed := r.chats[chatID]
	r.mu.RUnlock()
	if allowed {
		return true
	}
	return private && r.KnownUser(chatID)
}
