package executor

import (
	"errors"
	"strings"

	"github.com/goopg/goopg/internal/extension"
	"github.com/goopg/goopg/internal/parser"
)

// execLoad is LOAD: load_file, with the restriction that utility.c puts on
// ordinary users.
func (o *ddlOp) execLoad(s *parser.LoadStmt) error {
	m, err := extension.Resolve(s.File, o.ctx.NonSuperuserRole != "")
	if err != nil {
		return extensionError(err)
	}
	o.ctx.LoadLibrary(m)
	return nil
}

// extensionError gives an error of the extension package its SQLSTATE.
func extensionError(err error) error {
	var lib *extension.LibraryError
	var name *extension.NameError
	switch {
	case errors.As(err, &lib):
		return &ExecError{Code: lib.Code, Message: lib.Msg}
	case errors.As(err, &name):
		return &ExecError{Code: "22023", Message: name.Msg, Detail: name.Detail}
	}
	return err
}

// pgGetLoadedModules is dfmgr.c pg_get_loaded_modules().
func pgGetLoadedModules(ctx *Context, _ []Datum) ([]Row, error) {
	if ctx.LoadedModules == nil {
		return nil, nil
	}
	var rows []Row
	for _, name := range ctx.LoadedModules() {
		if m, ok := extension.FindModule(name); ok {
			row := Row{NullDatum, NullDatum, NewStringDatum(m.File())}
			if m.Version != "" {
				row[0], row[1] = NewStringDatum(m.Name), NewStringDatum(m.Version)
			}
			rows = append(rows, row)
		}
	}
	return rows, nil
}

func textOrNull(s string) Datum {
	if s == "" {
		return NullDatum
	}
	return NewStringDatum(s)
}

func pgAvailableExtensions(_ *Context, _ []Datum) ([]Row, error) {
	var rows []Row
	for _, e := range extension.All() {
		rows = append(rows, Row{NewStringDatum(e.Name), textOrNull(e.DefaultVersion), textOrNull(e.Comment)})
	}
	return rows, nil
}

func pgAvailableExtensionVersions(_ *Context, _ []Datum) ([]Row, error) {
	var rows []Row
	for _, e := range extension.All() {
		for _, v := range e.AvailableVersions() {
			requires := NullDatum
			if len(e.Requires) > 0 {
				requires = NewStringDatum("{" + strings.Join(e.Requires, ",") + "}")
			}
			rows = append(rows, Row{NewStringDatum(e.Name), NewStringDatum(v), NewBoolDatum(e.Superuser), NewBoolDatum(e.Trusted),
				NewBoolDatum(e.Relocatable), textOrNull(e.Schema), requires, textOrNull(e.Comment)})
		}
	}
	return rows, nil
}

func pgExtensionUpdatePaths(_ *Context, args []Datum) ([]Row, error) {
	e, err := findExtension(args[0].StringValue())
	if err != nil {
		return nil, err
	}
	var rows []Row
	for _, p := range e.UpdatePaths() {
		path := NullDatum
		if p.Path != nil {
			path = NewStringDatum(p.Source + "--" + strings.Join(p.Path, "--"))
		}
		rows = append(rows, Row{NewStringDatum(p.Source), NewStringDatum(p.Target), path})
	}
	return rows, nil
}

// findExtension is check_valid_extension_name and read_extension_control_file.
func findExtension(name string) (*extension.Extension, error) {
	if err := extension.CheckName(name); err != nil {
		return nil, extensionError(err)
	}
	e, ok := extension.Find(name)
	if !ok {
		return nil, &ExecError{Code: "0A000", Message: "extension \"" + name + "\" is not available",
			Hint: "The extension must first be installed on the system where PostgreSQL is running."}
	}
	return e, nil
}
