package catalog

import "testing"

func TestForeignRowState(t *testing.T) {
	c := NewInMemory()
	srv := c.RegisterForeignServer("s", "w", "", "", []string{"host=a"})
	um := c.RegisterUserMapping(10, "s", nil)
	before, mapping, epoch := c.ForeignServerState(srv.OID), c.UserMappingState(um.OID), c.ForeignRowEpoch()

	var log undoLog
	v := c.WithUndo(log.record)
	n := *srv
	n.Options = []string{"host=b"}
	v.UpdateForeignServer(n)
	v.ForeignRowChanged(srv.OID)
	changed, changedEpoch := c.ForeignServerState(srv.OID), c.ForeignRowEpoch()
	if changed.Equal(before) || changedEpoch == epoch {
		t.Error("the change is not visible")
	}
	if !c.UserMappingState(um.OID).Equal(mapping) {
		t.Error("the mapping counts as changed with its server")
	}

	log.run()
	after := c.ForeignServerState(srv.OID)
	if after.Options[0] != "host=a" || after.Equal(before) || after.Equal(changed) || c.ForeignRowEpoch() == changedEpoch {
		t.Errorf("after the rollback: %+v", after)
	}

	c.DropUserMapping(10, "s")
	if st := c.UserMappingState(um.OID); st.Found || st.Equal(mapping) {
		t.Errorf("after the drop: %+v", st)
	}
}
