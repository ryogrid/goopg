package postmaster

import (
	"errors"
	"fmt"

	"github.com/goopg/goopg/internal/executor"
	"github.com/goopg/goopg/internal/replication"
)

// subscriptionSlotHooks returns the executor hooks that create and drop a
// subscription's slot on its publisher, and that run ALTER SUBSCRIPTION's
// publication-existence check, mapping failures onto subscriptioncmds.c's
// errors:
//
//   - the publisher cannot be reached: 08006 "subscription \"%s\" could not
//     connect to the publisher: %s" (CREATE, and the same
//     ERRCODE_CONNECTION_FAILURE arm in AlterSubscription_refresh :844-850),
//     or 08006 "could not connect to publisher when attempting to drop
//     replication slot \"%s\": %s" with its ALTER SUBSCRIPTION hint (DROP);
//   - the publisher refuses CREATE_REPLICATION_SLOT: 08P01 "could not create
//     replication slot \"%s\": %s" (libpqrcv_create_slot);
//   - the publisher refuses DROP_REPLICATION_SLOT: 08006 "could not drop
//     replication slot \"%s\" on publisher: %s"
//     (ReplicationSlotDropAtPubNode with missing_ok = false);
//   - the publisher refuses check_publications' SELECT: XX000 "could not
//     receive list of publications from the publisher: %s" (:455-459, the
//     res->status != WALRCV_OK_TUPLES arm carries no errcode).
func (s *Server) subscriptionSlotHooks() (create func(subName, conninfo, slotName string, failover bool) error,
	drop func(subOID uint32, conninfo, slotName string, syncRels []uint32) ([]string, error),
	checkPubs func(subName, conninfo string, pubs []string) ([]string, error),
	refresh func(subName, conninfo string, dbOid uint32, pubs []string, copyData bool) error) {
	create = func(subName, conninfo, slotName string, failover bool) error {
		err := s.applyLauncher.CreatePublisherSlot(conninfo, slotName, failover)
		var rce *replication.RemoteCommandError
		switch {
		case err == nil:
			return nil
		case errors.As(err, &rce):
			return &executor.ExecError{Code: "08P01",
				Message: fmt.Sprintf("could not create replication slot \"%s\": %s", slotName, rce.Error())}
		default:
			return &executor.ExecError{Code: "08006",
				Message: fmt.Sprintf("subscription \"%s\" could not connect to the publisher: %v", subName, errors.Unwrap(err))}
		}
	}
	drop = func(subOID uint32, conninfo, slotName string, syncRels []uint32) ([]string, error) {
		// DropSubscription stops the subscription's workers before it
		// drops the slot; the apply worker would keep it active.
		s.applyLauncher.StopWorker(subOID)
		// The slots of unfinished table syncs come first. Without a main
		// slot an unreachable publisher is no error: the user cleans up.
		var dropped []string
		if len(syncRels) > 0 {
			slots := make([]string, len(syncRels))
			for i, rel := range syncRels {
				slots[i] = s.tableSyncSlotName(subOID, rel)
			}
			var err error
			dropped, err = s.applyLauncher.DropPublisherSyncSlots(conninfo, slots)
			var rce *replication.RemoteCommandError
			switch {
			case errors.As(err, &rce):
				return dropped, &executor.ExecError{Code: "08006", Message: err.Error()}
			case err != nil && slotName == "":
				return dropped, nil
			case err != nil:
				return dropped, dropSlotConnectError(slotName, err)
			}
		}
		if slotName == "" {
			return dropped, nil
		}
		err := s.applyLauncher.DropPublisherSlot(conninfo, slotName)
		var rce *replication.RemoteCommandError
		switch {
		case err == nil:
			return append(dropped, slotName), nil
		case errors.As(err, &rce):
			return dropped, &executor.ExecError{Code: "08006",
				Message: fmt.Sprintf("could not drop replication slot \"%s\" on publisher: %s", slotName, rce.Error())}
		default:
			return dropped, dropSlotConnectError(slotName, err)
		}
	}
	checkPubs = func(subName, conninfo string, pubs []string) ([]string, error) {
		missing, err := s.applyLauncher.CheckPublications(conninfo, pubs)
		var rce *replication.RemoteCommandError
		switch {
		case err == nil:
			// fetch_table_list runs before the slot is created
			// (CreateSubscription, AlterSubscription_refresh): a table the
			// publications publish with different column lists fails the
			// command before anything is created on the publisher.
			// M0149-0060.
			if len(pubs) > 0 {
				if _, ferr := s.applyLauncher.FetchPublicationTables(conninfo, pubs); ferr != nil {
					var cle *replication.ColumnListConflictError
					if errors.As(ferr, &cle) {
						return nil, &executor.ExecError{Code: "0A000", Message: cle.Error()}
					}
				}
			}
			return missing, nil
		case errors.As(err, &rce):
			return nil, &executor.ExecError{Code: "XX000",
				Message: fmt.Sprintf("could not receive list of publications from the publisher: %s", rce.Error())}
		default:
			return nil, &executor.ExecError{Code: "08006",
				Message: fmt.Sprintf("subscription \"%s\" could not connect to the publisher: %v", subName, errors.Unwrap(err))}
		}
	}
	refresh = func(subName, conninfo string, dbOid uint32, pubs []string, copyData bool) error {
		return s.RefreshSubscriptionOnPublisher(subName, conninfo, dbOid, pubs, copyData)
	}
	return create, drop, checkPubs, refresh
}

// dropSlotConnectError is ReportSlotConnectionError.
func dropSlotConnectError(slotName string, err error) error {
	return &executor.ExecError{Code: "08006",
		Message: fmt.Sprintf("could not connect to publisher when attempting to drop replication slot \"%s\": %v", slotName, errors.Unwrap(err)),
		Hint:    "Use ALTER SUBSCRIPTION ... DISABLE to disable the subscription, and then use ALTER SUBSCRIPTION ... SET (slot_name = NONE) to disassociate it from the slot."}
}

// checkPublicationsOrigin is the executor's CheckPublicationsOriginOnPublisher
// hook: check_publications_origin's publisher query, with PG's error
// ("could not receive list of replicated tables from the publisher").
// M0149-0062a.
func (s *Server) checkPublicationsOrigin(subName, conninfo string, pubs []string, exclude [][2]string) ([]string, error) {
	if s.applyLauncher == nil {
		return nil, nil
	}
	out, err := s.applyLauncher.CheckPublicationsOrigin(conninfo, pubs, exclude)
	if err == nil {
		return out, nil
	}
	var rce *replication.RemoteCommandError
	if errors.As(err, &rce) {
		return nil, &executor.ExecError{Code: "08006",
			Message: fmt.Sprintf("could not receive list of replicated tables from the publisher: %s", rce.Error())}
	}
	return nil, &executor.ExecError{Code: "08006",
		Message: fmt.Sprintf("subscription \"%s\" could not connect to the publisher: %v", subName, errors.Unwrap(err))}
}

// alterSubscriptionSlot is the executor's AlterSubscriptionSlot hook
// (AlterSubscription → walrcv_alter_slot). M0149-0068b.
func (s *Server) alterSubscriptionSlot(subName, conninfo, slotName string, twoPhase, failover *bool) error {
	err := s.applyLauncher.AlterPublisherSlot(conninfo, slotName, twoPhase, failover)
	var rce *replication.RemoteCommandError
	switch {
	case err == nil:
		return nil
	case errors.As(err, &rce):
		return &executor.ExecError{Code: "08P01",
			Message: fmt.Sprintf("could not alter replication slot \"%s\": %s", slotName, rce.Error())}
	default:
		return &executor.ExecError{Code: "08006",
			Message: fmt.Sprintf("subscription \"%s\" could not connect to the publisher: %v", subName, errors.Unwrap(err))}
	}
}
