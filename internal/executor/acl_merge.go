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

// aclItem is one AclItem: grantee 0 is PUBLIC, mode holds the privilege bits
// and, shifted by aclGrantOptionShift, their grant options.
type aclItem struct {
	grantee, grantor uint32
	mode             uint64
}

func (it aclItem) privs() uint64    { return it.mode & aclPrivMask }
func (it aclItem) goptions() uint64 { return it.mode >> aclGrantOptionShift }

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
		it := aclItem{mode: mode}
		var ok bool
		if it.grantor, ok = im.RoleOID(grantor); !ok {
			continue
		}
		if grantee != "" {
			if it.grantee, ok = im.RoleOID(grantee); !ok {
				continue
			}
		}
		out = append(out, it)
	}
	return out, nil
}

// aclFormatItems renders items as aclitem[] text.
func aclFormatItems(im *catalog.InMemory, items []aclItem) string {
	parts := make([]string, len(items))
	for i, it := range items {
		parts[i] = aclPutid(im.RoleNameForOID(it.grantee)) + "=" + aclModeToPrivLetters(it.mode) +
			"/" + aclPutid(im.RoleNameForOID(it.grantor))
	}
	return "{" + strings.Join(parts, ",") + "}"
}

// aclMaskOf is aclmask: what role holds of mask, directly, through PUBLIC, or
// through a role whose privileges it has.
func aclMaskOf(im *catalog.InMemory, items []aclItem, role, owner uint32, mask uint64) uint64 {
	var result uint64
	if im.HasPrivsOfRole(role, owner) {
		result = mask &^ aclPrivMask
	}
	for _, it := range items {
		if it.mode&mask&^result != 0 && (it.grantee == 0 || im.HasPrivsOfRole(role, it.grantee)) {
			result |= it.mode & mask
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
		candidates = append(candidates, it.grantee)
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
			if it.grantee == c {
				has |= it.goptions() & privs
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
	if add && mod.goptions() != 0 {
		if err := aclCheckCircularity(im, items, mod, owner); err != nil {
			return nil, err
		}
	}
	out := slices.Clone(items)
	i := slices.IndexFunc(out, func(it aclItem) bool { return it.grantee == mod.grantee && it.grantor == mod.grantor })
	if i < 0 {
		i = len(out)
		out = append(out, aclItem{grantee: mod.grantee, grantor: mod.grantor})
	}
	old := out[i]
	if add {
		out[i].mode |= mod.mode
	} else {
		out[i].mode &^= mod.mode
	}
	lost := old.goptions() &^ out[i].goptions()
	if out[i].mode == 0 {
		out = slices.Delete(out, i, i+1)
	}
	if lost == 0 {
		return out, nil
	}
	return aclRecursiveRevoke(im, out, mod.grantee, lost, cascade, owner)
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
		i := slices.IndexFunc(items, func(it aclItem) bool { return it.grantor == grantee && it.privs()&privs != 0 })
		if i < 0 {
			return items, nil
		}
		if !cascade {
			return nil, &ExecError{Code: "2BP01", Message: "dependent privileges exist",
				Hint: "Use CASCADE to revoke them too."}
		}
		var err error
		items, err = aclUpdateItems(im, items, aclItem{grantee: items[i].grantee, grantor: grantee,
			mode: privs | privs<<aclGrantOptionShift}, false, true, owner)
		if err != nil {
			return nil, err
		}
	}
}

// aclCheckCircularity is check_circularity: mod's grantor must hold the grant
// options without the help of mod's grantee.
func aclCheckCircularity(im *catalog.InMemory, items []aclItem, mod aclItem, owner uint32) error {
	if mod.grantor == owner {
		return nil
	}
	for {
		i := slices.IndexFunc(items, func(it aclItem) bool { return it.grantee == mod.grantee && it.goptions() != 0 })
		if i < 0 {
			break
		}
		var err error
		if items, err = aclUpdateItems(im, items, items[i], false, true, owner); err != nil {
			return err
		}
	}
	want := mod.goptions() << aclGrantOptionShift
	if aclMaskOf(im, items, mod.grantor, owner, want) != want {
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
}

// aclRestrictGrant is select_best_grantor and restrict_and_check_grant: who
// grants, and which of the privileges. all is the object class's full
// privilege set.
func aclRestrictGrant(ctx *Context, im *catalog.InMemory, items []aclItem, owner uint32, all uint64, g aclGrantSpec) (grantor uint32, avail uint64, err error) {
	grantor, avail = aclSelectBestGrantor(im, currentRoleOID(im, ctx), g.privs, items, owner)
	if avail == 0 && aclMaskOf(im, items, grantor, owner, all|all<<aclGrantOptionShift) == 0 {
		return 0, 0, &ExecError{Code: "42501", Message: fmt.Sprintf("permission denied for %s %s", g.class, g.objName)}
	}
	code, verb := "01007", "were granted"
	if g.revoke {
		code, verb = "01006", "could be revoked"
	}
	if avail == 0 {
		ctx.AddWarningWithHint(code, fmt.Sprintf("no privileges %s for \"%s\"", verb, g.objName), "")
	} else if !g.allPrivs && avail != g.privs {
		ctx.AddWarningWithHint(code, fmt.Sprintf("not all privileges %s for \"%s\"", verb, g.objName), "")
	}
	return grantor, avail, nil
}

// restrictOldGrant is aclRestrictGrant for the kinds of object whose ACL is
// still changed privilege by privilege. The empty text is acldefault, with
// the letters public for PUBLIC. It returns the privileges to change, by name,
// and the grantor's name.
func restrictOldGrant(ctx *Context, im *catalog.InMemory, g aclGrantSpec, owner uint32, text, letters, public string, privs []string) ([]string, string, error) {
	all, _ := aclModeFromPrivLetters(letters)
	items := []aclItem{{grantee: owner, grantor: owner, mode: all}}
	if text != "" {
		var err error
		if items, err = aclParseItems(im, text); err != nil {
			return nil, "", err
		}
	} else if mode, _ := aclModeFromPrivLetters(public); mode != 0 {
		items = append(items, aclItem{grantor: owner, mode: mode})
	}
	for _, p := range privs {
		g.privs |= aclPrivBits[strings.ToUpper(p)]
	}
	g.allPrivs = g.privs == all && len(privs) > 1
	grantor, avail, err := aclRestrictGrant(ctx, im, items, owner, all, g)
	if err != nil {
		return nil, "", err
	}
	var out []string
	for _, p := range privs {
		if aclPrivBits[strings.ToUpper(p)]&avail != 0 {
			out = append(out, p)
		}
	}
	return out, im.RoleNameForOID(grantor), nil
}

// aclApplyGrant is aclRestrictGrant and merge_acl_with_grant, in
// ExecGrant_common's order.
func aclApplyGrant(ctx *Context, im *catalog.InMemory, items []aclItem, owner uint32, all uint64, g aclGrantSpec) ([]aclItem, error) {
	grantor, avail, err := aclRestrictGrant(ctx, im, items, owner, all, g)
	if err != nil {
		return nil, err
	}
	for _, grantee := range g.grantees {
		if !g.revoke && g.grantOption && grantee == 0 {
			return nil, &ExecError{Code: "0LP01", Message: catalog.GrantOptionToPublicMessage}
		}
		mod := aclItem{grantee: grantee, grantor: grantor}
		if !g.revoke || !g.grantOption {
			mod.mode |= avail
		}
		if g.revoke || g.grantOption {
			mod.mode |= avail << aclGrantOptionShift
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
