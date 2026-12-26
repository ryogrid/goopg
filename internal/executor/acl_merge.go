package executor

import (
	"fmt"
	"math/bits"
	"slices"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
)

// A port of acl.c's Acl arithmetic (aclupdate, aclmask, select_best_grantor)
// and aclchk.c's merge_acl_with_grant and restrict_and_check_grant.
// M0149-0001h1a, M0146-0161a.

const aclPrivMask = uint64(1)<<aclGrantOptionShift - 1

type aclItem = catalog.ACLItem

func aclPrivsOf(it aclItem) uint64    { return it.Mode & aclPrivMask }
func aclGoptionsOf(it aclItem) uint64 { return it.Mode >> aclGrantOptionShift }

// aclParseItems reads aclitem[] text. An entry that names a role which no
// longer exists is dropped: a zero OID would turn it into PUBLIC.
func aclParseItems(im *catalog.InMemory, text string) ([]aclItem, error) {
	body := strings.TrimSuffix(strings.TrimPrefix(strings.TrimSpace(text), "{"), "}")
	var out []aclItem
	for _, item := range splitTopLevelAclItems(body) {
		grantee, mode, grantor, err := parseAclItemText(item)
		if err != nil {
			return nil, err
		}
		it := aclItem{Mode: mode}
		var ok bool
		if it.Grantor, ok = im.RoleOID(grantor); !ok {
			continue
		}
		if grantee != "" {
			if it.Grantee, ok = im.RoleOID(grantee); !ok {
				continue
			}
		}
		out = append(out, it)
	}
	return out, nil
}

// aclFormatItems renders items as aclitem[] text.
func aclFormatItems(im *catalog.InMemory, items []aclItem) string { return im.ACLItemsText(items) }

// aclMaskOf is aclmask: what role holds of mask, directly, through PUBLIC, or
// through a role whose privileges it has.
func aclMaskOf(im *catalog.InMemory, items []aclItem, role, owner uint32, mask uint64) uint64 {
	var result uint64
	if im.HasPrivsOfRole(role, owner) {
		result = mask &^ aclPrivMask
	}
	for _, it := range items {
		if it.Mode&mask&^result != 0 && (it.Grantee == 0 || im.HasPrivsOfRole(role, it.Grantee)) {
			result |= it.Mode & mask
		}
	}
	return result
}

// aclSelectBestGrantor is select_best_grantor: the role to record as grantor,
// and which of privs it may grant.
func aclSelectBestGrantor(im *catalog.InMemory, role uint32, privs uint64, items []aclItem, owner uint32) (grantor uint32, avail uint64) {
	if role == owner || im.IsSuperuser(role) {
		return owner, privs
	}
	candidates := []uint32{role, owner}
	for _, it := range items {
		candidates = append(candidates, it.Grantee)
	}
	grantor = role
	for i, c := range candidates {
		if c == 0 || slices.Contains(candidates[:i], c) || !im.HasPrivsOfRole(role, c) {
			continue
		}
		var has uint64 // aclmask_direct
		if c == owner {
			has = privs
		}
		for _, it := range items {
			if it.Grantee == c {
				has |= aclGoptionsOf(it) & privs
			}
		}
		if has == privs {
			return c, has
		}
		if bits.OnesCount64(has) > bits.OnesCount64(avail) {
			grantor, avail = c, has
		}
	}
	return grantor, avail
}

// aclUpdateItems is aclupdate: it adds mod's bits to, or removes them from, the
// entry with mod's grantee and grantor. items is not modified.
func aclUpdateItems(im *catalog.InMemory, items []aclItem, mod aclItem, add, cascade bool, owner uint32) ([]aclItem, error) {
	if add && aclGoptionsOf(mod) != 0 {
		if err := aclCheckCircularity(im, items, mod, owner); err != nil {
			return nil, err
		}
	}
	out := slices.Clone(items)
	i := slices.IndexFunc(out, func(it aclItem) bool { return it.Grantee == mod.Grantee && it.Grantor == mod.Grantor })
	if i < 0 {
		i = len(out)
		out = append(out, aclItem{Grantee: mod.Grantee, Grantor: mod.Grantor})
	}
	old := out[i]
	if add {
		out[i].Mode |= mod.Mode
	} else {
		out[i].Mode &^= mod.Mode
	}
	lost := aclGoptionsOf(old) &^ aclGoptionsOf(out[i])
	if out[i].Mode == 0 {
		out = slices.Delete(out, i, i+1)
	}
	if lost == 0 {
		return out, nil
	}
	return aclRecursiveRevoke(im, out, mod.Grantee, lost, cascade, owner)
}

// aclRecursiveRevoke is recursive_revoke: the privileges grantee passed on
// with grant options it no longer has go too, or under RESTRICT the statement
// fails.
func aclRecursiveRevoke(im *catalog.InMemory, items []aclItem, grantee uint32, privs uint64, cascade bool, owner uint32) ([]aclItem, error) {
	if grantee == owner {
		return items, nil
	}
	privs &^= aclMaskOf(im, items, grantee, owner, privs<<aclGrantOptionShift) >> aclGrantOptionShift
	for {
		i := slices.IndexFunc(items, func(it aclItem) bool { return it.Grantor == grantee && aclPrivsOf(it)&privs != 0 })
		if i < 0 {
			return items, nil
		}
		if !cascade {
			return nil, &ExecError{Code: "2BP01", Message: "dependent privileges exist",
				Hint: "Use CASCADE to revoke them too."}
		}
		var err error
		items, err = aclUpdateItems(im, items, aclItem{Grantee: items[i].Grantee, Grantor: grantee,
			Mode: privs | privs<<aclGrantOptionShift}, false, true, owner)
		if err != nil {
			return nil, err
		}
	}
}

// aclCheckCircularity is check_circularity: mod's grantor must hold the grant
// options without the help of mod's grantee.
func aclCheckCircularity(im *catalog.InMemory, items []aclItem, mod aclItem, owner uint32) error {
	if mod.Grantor == owner {
		return nil
	}
	for {
		i := slices.IndexFunc(items, func(it aclItem) bool { return it.Grantee == mod.Grantee && aclGoptionsOf(it) != 0 })
		if i < 0 {
			break
		}
		var err error
		if items, err = aclUpdateItems(im, items, items[i], false, true, owner); err != nil {
			return err
		}
	}
	want := aclGoptionsOf(mod) << aclGrantOptionShift
	if aclMaskOf(im, items, mod.Grantor, owner, want) != want {
		return &ExecError{Code: "0LP01", Message: "grant options cannot be granted back to your own grantor"}
	}
	return nil
}

// aclGrantSpec is one GRANT or REVOKE applied to one object's ACL.
type aclGrantSpec struct {
	revoke, grantOption, cascade bool // grantOption: WITH GRANT OPTION, or GRANT OPTION FOR
	allPrivs                     bool // ALL [PRIVILEGES] was written
	grantees                     []uint32
	privs                        uint64
	class                        string // "table", "function", ... for "permission denied for"
	objName                      string
	column                       string // of relation objName, for a column's ACL
}

// what names the object in warnings.
func (g aclGrantSpec) what() string {
	if g.column != "" {
		return fmt.Sprintf("column \"%s\" of relation \"%s\"", g.column, g.objName)
	}
	return "\"" + g.objName + "\""
}

// aclRestrictGrant is select_best_grantor and restrict_and_check_grant: who
// grants, and which of the privileges. all is the object class's full
// privilege set.
func aclRestrictGrant(ctx *Context, im *catalog.InMemory, items []aclItem, owner uint32, all uint64, g aclGrantSpec) (grantor uint32, avail uint64, err error) {
	grantor, avail = aclSelectBestGrantor(im, currentRoleOID(im, ctx), g.privs, items, owner)
	if avail == 0 && aclMaskOf(im, items, grantor, owner, all|all<<aclGrantOptionShift) == 0 {
		what := g.class + " " + g.objName
		if g.column != "" {
			what = g.what()
		}
		return 0, 0, &ExecError{Code: "42501", Message: "permission denied for " + what}
	}
	code, verb := "01007", "were granted"
	if g.revoke {
		code, verb = "01006", "could be revoked"
	}
	if avail == 0 {
		ctx.AddWarningWithHint(code, fmt.Sprintf("no privileges %s for %s", verb, g.what()), "")
	} else if !g.allPrivs && avail != g.privs {
		ctx.AddWarningWithHint(code, fmt.Sprintf("not all privileges %s for %s", verb, g.what()), "")
	}
	return grantor, avail, nil
}

// aclApplyGrant is aclRestrictGrant and merge_acl_with_grant, in
// ExecGrant_common's order.
func aclApplyGrant(ctx *Context, im *catalog.InMemory, items []aclItem, owner uint32, all uint64, g aclGrantSpec) ([]aclItem, error) {
	grantor, avail, err := aclRestrictGrant(ctx, im, items, owner, all, g)
	if err != nil {
		return nil, err
	}
	return aclMergeGrant(im, items, owner, grantor, avail, g)
}

// aclMergeGrant is merge_acl_with_grant for the privileges avail.
func aclMergeGrant(im *catalog.InMemory, items []aclItem, owner, grantor uint32, avail uint64, g aclGrantSpec) ([]aclItem, error) {
	for _, grantee := range g.grantees {
		if !g.revoke && g.grantOption && grantee == 0 {
			return nil, &ExecError{Code: "0LP01", Message: catalog.GrantOptionToPublicMessage}
		}
		mod := aclItem{Grantee: grantee, Grantor: grantor}
		if !g.revoke || !g.grantOption {
			mod.Mode |= avail
		}
		if g.revoke || g.grantOption {
			mod.Mode |= avail << aclGrantOptionShift
		}
		var err error
		if items, err = aclUpdateItems(im, items, mod, !g.revoke, g.cascade, owner); err != nil {
			return nil, err
		}
	}
	return items, nil
}

// aclRoleNames resolves the RoleSpecs of a GRANT or REVOKE (get_rolespec_oid)
// to role names; PUBLIC stays "PUBLIC".
func aclRoleNames(ctx *Context, im *catalog.InMemory, specs []string) ([]string, error) {
	out := make([]string, len(specs))
	for i, name := range specs {
		switch strings.ToLower(name) {
		case "public":
			out[i] = "PUBLIC"
			continue
		case "current_user", "current_role", "user":
			name = ctx.EffectiveUserName()
		case "session_user":
			name = ctx.SessionUserName()
		}
		if _, ok := im.RoleOID(name); !ok {
			return nil, &ExecError{Code: "42704", Message: fmt.Sprintf("role \"%s\" does not exist", name)}
		}
		im.NoteRoleSpelling(name)
		out[i] = name
	}
	return out, nil
}

func aclRoleOIDs(ctx *Context, im *catalog.InMemory, specs []string) ([]uint32, error) {
	names, err := aclRoleNames(ctx, im, specs)
	if err != nil {
		return nil, err
	}
	out := make([]uint32, len(names))
	for i, name := range names {
		if name != "PUBLIC" {
			out[i], _ = im.RoleOID(name)
		}
	}
	return out, nil
}

// aclCheckGrantedBy rejects a GRANTED BY that is not the current user
// (ExecuteGrantStmt).
func aclCheckGrantedBy(ctx *Context, im *catalog.InMemory, grantedBy string) error {
	if grantedBy == "" {
		return nil
	}
	names, err := aclRoleNames(ctx, im, []string{grantedBy})
	if err != nil {
		return err
	}
	return checkGrantedByCurrentUser(ctx.ActingRole(), names[0])
}

// recordCatalogUndo runs undo if the transaction, or the savepoint the change
// was made in, is rolled back: goopg's in-memory catalog is not transactional.
func recordCatalogUndo(ctx *Context, undo func()) {
	if sess, ok := ctx.Session.(*BasicSession); ok && sess.TracksDDLUndo() {
		sess.RecordSavepointUndo(undo)
	}
}
