package optimizer

import (
	"errors"
	"reflect"
	"testing"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

func TestForeignGet(t *testing.T) {
	im := catalog.NewInMemory()
	im.RegisterRoleWithOID("me", 16400)
	im.RegisterRoleWithOID("you", 16401)
	im.AddForeignDataWrapper(catalog.ForeignDataWrapper{Name: "w"})
	s1, _ := im.AddForeignServer(catalog.ForeignServer{Name: "s1", FdwName: "w"})
	s2, _ := im.AddForeignServer(catalog.ForeignServer{Name: "s2", FdwName: "w"})
	pub, _ := im.AddUserMapping(catalog.UserMapping{SrvName: "s1", Options: []string{"user=pub"}})
	mine, _ := im.AddUserMapping(catalog.UserMapping{UserOID: 16400, SrvName: "s1", Options: []string{"user=me", "password=a=b", "x="}})
	im.AddUserMapping(catalog.UserMapping{UserOID: 16400, SrvName: "s2"})
	tbl, err := im.CreateTable(parser.ObjectName{Schema: "public", Name: "ft"}, []catalog.Column{
		{Name: "a", Type: catalog.Type{Name: "int4"}}, {Name: "b", Type: catalog.Type{Name: "int4"}, FDWOptions: []string{"n=v"}}})
	if err != nil {
		t.Fatal(err)
	}

	wantErr := func(err error, code, msg string) {
		t.Helper()
		var pe *PlanError
		if !errors.As(err, &pe) || pe.Code != code || pe.Message != msg {
			t.Errorf("got %v, want %s: %s", err, code, msg)
		}
	}
	um, err := GetUserMapping(im, 16400, s1.OID)
	if err != nil || um.OID != mine.OID || um.UserOID != 16400 || um.Server != s1 ||
		!reflect.DeepEqual(um.Options, []ForeignOption{{"user", "me"}, {"password", "a=b"}, {"x", ""}}) {
		t.Errorf("own mapping: %+v, %v", um, err)
	}
	um, err = GetUserMapping(im, 16401, s1.OID)
	if err != nil || um.OID != pub.OID || um.UserOID != 16401 || !reflect.DeepEqual(um.Options, []ForeignOption{{"user", "pub"}}) {
		t.Errorf("mapping of PUBLIC: %+v, %v", um, err)
	}
	_, err = GetUserMapping(im, 16401, s2.OID)
	wantErr(err, "42704", `user mapping not found for user "you", server "s2"`)
	_, err = GetUserMapping(im, 0, s2.OID)
	wantErr(err, "42704", `user mapping not found for user "public", server "s2"`)
	_, err = GetUserMapping(im, 0, 1)
	wantErr(err, "XX000", "cache lookup failed for foreign server 1")
	_, err = GetForeignDataWrapper(im, 1)
	wantErr(err, "XX000", "cache lookup failed for foreign-data wrapper 1")

	_, err = GetForeignTable(im, tbl)
	if err == nil {
		t.Error("a plain table is a foreign table")
	}
	tbl.ForeignServerName, tbl.ForeignOptions = "s1", []string{"schema_name=S"}
	ft, err := GetForeignTable(im, tbl)
	if err != nil {
		t.Fatal(err)
	}
	cols, err := GetForeignColumnOptions(tbl, 2)
	if err != nil {
		t.Fatal(err)
	}
	// Changes do not reach what was returned.
	tbl.ForeignOptions[0], tbl.Columns[1].FDWOptions[0] = "x=y", "x=y"
	im.RenameForeignServer(s1, "s9")
	if ft.RelOID != tbl.OID || ft.Server.Name != "s1" || !reflect.DeepEqual(ft.Options, []ForeignOption{{"schema_name", "S"}}) {
		t.Errorf("foreign table: %+v", ft)
	}
	if !reflect.DeepEqual(cols, []ForeignOption{{"n", "v"}}) {
		t.Errorf("column options: %v", cols)
	}
	if cols, err := GetForeignColumnOptions(tbl, 1); err != nil || len(cols) != 0 {
		t.Errorf("options of column 1: %v, %v", cols, err)
	}
	_, err = GetForeignColumnOptions(tbl, 3)
	if err == nil {
		t.Error("column 3 exists")
	}
}
