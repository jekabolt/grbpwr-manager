package admin

import (
	"context"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/jekabolt/grbpwr-manager/internal/aiprov"
)

// SetStorageRoom hangs the team's storage cap on the paid and import doors (lane X11): room answers
// non-nil when the team in ctx is at its cap (bucket.Bucket.StorageRoom). Call before serving.
func (s *Server) SetStorageRoom(room func(ctx context.Context) error) { s.storageRoom = room }

// storageRoomCheck: RESOURCE_EXHAUSTED storage_full when the team is at its cap; nil without a gate.
func (s *Server) storageRoomCheck(ctx context.Context) error {
	if s.storageRoom == nil {
		return nil
	}
	if s.storageRoom(ctx) != nil {
		return status.Error(codes.ResourceExhausted, "storage_full")
	}
	return nil
}

// AICapRefusal is the one message of a call refused by the team's monthly AI cap (teams-guard lane
// 3): RESOURCE_EXHAUSTED, lowercase, short — the client shows it as it is.
const AICapRefusal = "monthly ai limit reached"

// AISpendUnrecordedRefusal: a capped team's call could not be booked, so it was not made (fail
// closed). UNAVAILABLE: trying again later is the right move.
const AISpendUnrecordedRefusal = "ai spend not recorded, try again"

// AICapStatus maps the cap's two refusals to their gRPC status; nil for any other error.
func AICapStatus(err error) error {
	switch {
	case aiprov.IsSpendCapReached(err):
		return status.Error(codes.ResourceExhausted, AICapRefusal)
	case aiprov.IsSpendUnrecorded(err):
		return status.Error(codes.Unavailable, AISpendUnrecordedRefusal)
	}
	return nil
}

// SetAICapCheck hangs the team's monthly AI cap on the doors of the paid async verbs (lane 3):
// check is aiprov.Ledger.CheckCap. Every paid call is gated again at its own ledger row; the door
// only spares a person a run that would fail in the queue. nil = no check. Call before serving.
func (s *Server) SetAICapCheck(check func(ctx context.Context) error) { s.aiCapCheck = check }

// aiCapDoor: RESOURCE_EXHAUSTED when the team is at its cap, UNAVAILABLE when its month cannot be
// read (fail closed); nil without a check or for a team with no cap.
func (s *Server) aiCapDoor(ctx context.Context) error {
	if s.aiCapCheck == nil {
		return nil
	}
	if err := s.aiCapCheck(ctx); err != nil {
		if st := AICapStatus(err); st != nil {
			return st
		}
		return status.Error(codes.Unavailable, AISpendUnrecordedRefusal)
	}
	return nil
}
