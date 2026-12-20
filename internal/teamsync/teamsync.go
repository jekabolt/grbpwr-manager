// Package teamsync mirrors a team member onto the team database's admins table.
//
// Every team database keeps one admins row per member (02-DESIGN §3): username = the platform
// handle, is_super = owner, password = an unusable random value (members sign in through the
// platform, never with a team-local password), admin_permission = the member's section RBAC.
//
// The ctx must carry the team: the write goes to that team's database through the routing pool.
// A ctx without a team is refused here, before any statement, whatever the teams mode.
package teamsync

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"

	"github.com/jekabolt/grbpwr-manager/internal/dependency"
	"github.com/jekabolt/grbpwr-manager/internal/entity"
	"github.com/jekabolt/grbpwr-manager/internal/tenant"
)

// unusablePrefix marks a password hash nothing can match: pwhash.Validate needs five '$' fields.
const unusablePrefix = "!unusable$"

// MirrorRole writes a member's role onto their admins row in the ctx team's database: the super flag
// (dependency.Admin.SetAccountRole). A promotion keeps the member's sections behind the flag, so a
// step down gives back exactly the sections they had; a step down of a row with no sections at all
// (invited straight as an owner) writes fallback, the new member's grant, under the same row lock. It
// never enables the row and never clears join_pending: a row is turned on only by whoever turned it
// off (an access write's last step, an invite's accept, an explicit enable). A missing row (a mirror
// write lost earlier) is created: an owner's with no rows, a member's with fallback.
func MirrorRole(ctx context.Context, admins dependency.Admin, handle string, super bool, fallback []entity.AdminPermission) error {
	if _, ok := tenant.From(ctx); !ok {
		return tenant.ErrNoTenant
	}
	handle = strings.TrimSpace(handle)
	if handle == "" {
		return errors.New("teamsync: empty handle")
	}
	if super {
		fallback = nil
	}
	found, err := admins.SetAccountRole(ctx, handle, super, fallback)
	if err != nil {
		return fmt.Errorf("teamsync: set role of %s: %w", handle, err)
	}
	if found {
		return nil
	}
	hash, err := unusableHash()
	if err != nil {
		return err
	}
	if err := admins.AddAccount(ctx, handle, hash, super, fallback); err != nil {
		return fmt.Errorf("teamsync: add %s: %w", handle, err)
	}
	return nil
}

// RestoreOwner writes an owner's row back after an access write lost the race to a promotion: super
// (the rights that write staged stay behind the flag, as any owner's do), enabled. The enable is that
// write's own: its stage turned the row off. A missing row is created as an owner's.
func RestoreOwner(ctx context.Context, admins dependency.Admin, handle string) error {
	if err := MirrorRole(ctx, admins, handle, true, nil); err != nil {
		return err
	}
	return EnableAdmin(ctx, admins, handle)
}

// DisableAdmin disables the member's admins row in the ctx team's database. A member with no row
// is already locked out: no error.
func DisableAdmin(ctx context.Context, admins dependency.Admin, handle string) error {
	if _, ok := tenant.From(ctx); !ok {
		return tenant.ErrNoTenant
	}
	handle = strings.TrimSpace(handle)
	if handle == "" {
		return errors.New("teamsync: empty handle")
	}
	cur, err := admins.GetAdminByUsername(ctx, handle)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return fmt.Errorf("teamsync: read %s: %w", handle, err)
	}
	if cur.Disabled {
		return nil
	}
	if err := admins.SetAccountDisabled(ctx, handle, true); err != nil {
		return fmt.Errorf("teamsync: disable %s: %w", handle, err)
	}
	return nil
}

// StageAdmin is the first half of a fail-closed rights change: the member's admins row in the ctx
// team's database ends DISABLED, not super, with these permissions. A disabled row refuses the
// member's live tokens at their next call and every sign-in. The disable is written before the
// rights and clears join_pending, so no sign-in mints either set and no unfinished invite join
// enables the row meanwhile. A missing row is created with these rights, then disabled. EnableAdmin
// is the second half; until it runs the member is locked out.
func StageAdmin(ctx context.Context, admins dependency.Admin, handle string, perms []entity.AdminPermission) error {
	if _, ok := tenant.From(ctx); !ok {
		return tenant.ErrNoTenant
	}
	handle = strings.TrimSpace(handle)
	if handle == "" {
		return errors.New("teamsync: empty handle")
	}
	cur, err := admins.GetAdminByUsername(ctx, handle)
	switch {
	case err == nil:
		if !cur.Disabled || cur.JoinPending {
			if err := admins.SetAccountDisabled(ctx, handle, true); err != nil {
				return fmt.Errorf("teamsync: stage-disable %s: %w", handle, err)
			}
		}
		if err := admins.SetAccountPermissions(ctx, handle, false, perms); err != nil {
			return fmt.Errorf("teamsync: stage permissions of %s: %w", handle, err)
		}
		return nil
	case errors.Is(err, sql.ErrNoRows):
		hash, err := unusableHash()
		if err != nil {
			return err
		}
		if err := admins.AddAccount(ctx, handle, hash, false, perms); err != nil {
			return fmt.Errorf("teamsync: stage-add %s: %w", handle, err)
		}
		if err := admins.SetAccountDisabled(ctx, handle, true); err != nil {
			return fmt.Errorf("teamsync: stage-disable %s: %w", handle, err)
		}
		return nil
	default:
		return fmt.Errorf("teamsync: read %s: %w", handle, err)
	}
}

// EnableAdmin enables the member's admins row in the ctx team's database (join_pending cleared). An
// enabled row is left as it is; a missing row is an error (nothing to enable).
func EnableAdmin(ctx context.Context, admins dependency.Admin, handle string) error {
	if _, ok := tenant.From(ctx); !ok {
		return tenant.ErrNoTenant
	}
	handle = strings.TrimSpace(handle)
	if handle == "" {
		return errors.New("teamsync: empty handle")
	}
	cur, err := admins.GetAdminByUsername(ctx, handle)
	if err != nil {
		return fmt.Errorf("teamsync: read %s: %w", handle, err)
	}
	if !cur.Disabled && !cur.JoinPending {
		return nil
	}
	if err := admins.SetAccountDisabled(ctx, handle, false); err != nil {
		return fmt.Errorf("teamsync: enable %s: %w", handle, err)
	}
	return nil
}

func unusableHash() (string, error) {
	b := make([]byte, 24)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("teamsync: random: %w", err)
	}
	return unusablePrefix + hex.EncodeToString(b), nil
}
