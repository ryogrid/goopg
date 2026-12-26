package executor

import (
	"fmt"
	"slices"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/utils/misc"
)

// checkParameterACLName ports check_GUC_name_for_parameter_acl (guc.c): a
// brand-new pg_parameter_acl entry may only be minted for a name that is
// either a real (compiled-in) GUC or syntactically a valid custom/extension
// GUC name (config.IsCustomGUCName — two or more dot-separated simple
// identifiers) outside the reserved prefixes of the loaded libraries. A
// single-part
// unrecognized name raises 42704 (undefined_object, matching
// assignable_custom_variable_name's "no separator" branch); a dotted name
// that fails the custom-name syntax check raises 42602 (invalid_name,
// matching its "invalid configuration parameter name" branch).
// M0119-0004-ACLHEAP (parameter ACL half).
func (o *ddlOp) checkParameterACLName(name string) error {
	if o.ctx.GetSetting != nil {
		if _, ok := o.ctx.GetSetting(name); ok {
			return nil
		}
	}
	check := o.ctx.CheckSettingName
	if check == nil {
		check = misc.CheckCustomName
	}
	if err := check(name); err != nil {
		return execErrorFromGUCError(0, err)
	}
	return nil
}

// parameterACLClass: the bootstrap superuser owns every parameter.
var parameterACLClass = aclClass{letters: "sA", name: "parameter"}

// execParameterACLChange is GRANT and REVOKE ... ON PARAMETER:
// objectNamesToOids, which makes the row of a parameter that has none but not
// for a REVOKE, and ExecGrant_Parameter.
func (o *ddlOp) execParameterACLChange(pc *parser.ParameterACLChange) error {
	ctx := o.ctx
	im, ok := underlyingInMemory(ctx.Catalog)
	if !ok {
		return &ExecError{Code: "0A000", Message: "GRANT ON PARAMETER is not supported by this catalog"}
	}
	if err := aclCheckGrantedBy(ctx, im, pc.GrantedBy); err != nil {
		return err
	}
	for _, name := range pc.ParamNames {
		if _, exists := im.ParameterACL(name); !exists && !pc.Revoke {
			if err := o.checkParameterACLName(name); err != nil {
				return err
			}
		}
	}
	spec := aclGrantSpec{revoke: pc.Revoke, grantOption: pc.WithGrantOption || pc.GrantOptionFor, cascade: pc.Cascade,
		class: "parameter"}
	var err error
	if spec.grantees, err = aclRoleOIDs(ctx, im, pc.Grantees); err != nil {
		return err
	}
	for _, p := range pc.Privileges {
		if p == "ALL" || p == "ALL PRIVILEGES" {
			spec.privs, spec.allPrivs = parameterACLClass.all(), true
			break
		}
		bit, known := aclPrivBits[p]
		if !known {
			return &ExecError{Code: "42601", Message: fmt.Sprintf("unrecognized privilege type \"%s\"", strings.ToLower(p))}
		}
		if bit&^parameterACLClass.all() != 0 {
			return &ExecError{Code: "0LP01", Message: fmt.Sprintf("invalid privilege type %s for parameter", p)}
		}
		spec.privs |= bit
	}
	for _, name := range pc.ParamNames {
		if err := changeParameterACL(ctx, im, name, spec); err != nil {
			return err
		}
	}
	return nil
}

// changeParameterACL is ExecGrant_Parameter's loop body.
func changeParameterACL(ctx *Context, im *catalog.InMemory, name string, g aclGrantSpec) error {
	const owner = catalog.BootstrapSuperuserOID
	def := parameterACLClass.acldefault(owner)
	p, exists := im.ParameterACL(name)
	if !exists {
		if g.revoke {
			return nil
		}
		p = catalog.ParameterACL{Name: name, Items: def}
	}
	g.objName = strings.ToLower(name)
	items, err := aclApplyGrant(ctx, im, p.Items, owner, parameterACLClass.all(), g)
	if err != nil {
		return err
	}
	p.Items = items
	drop := slices.Equal(items, def)
	if drop && !exists {
		return nil
	}
	return storeParameterACL(ctx, im, p, drop)
}

// roleHasParameterPriv is pg_parameter_aclcheck. Without a row only a
// superuser passes.
func roleHasParameterPriv(im *catalog.InMemory, name string, role uint32, priv uint64) bool {
	if im.IsSuperuser(role) {
		return true
	}
	p, ok := im.ParameterACL(name)
	return ok && aclMaskOf(im, p.Items, role, catalog.BootstrapSuperuserOID, priv) != 0
}
