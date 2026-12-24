package shiftpush

import (
	"context"
	"fmt"
	"strings"

	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/primitive"
	"go.mongodb.org/mongo-driver/mongo/options"

	"github.com/linesmerrill/police-cad-api/models"
)

const (
	// onDutyLabel is the StatusLabel the app gives police, EMS, fire and
	// dispatch shifts. Other jobs ("On shift") have no unit status or calls.
	onDutyLabel = "On duty"
	// activeCallLabel stands in for a call with no type. The title is never
	// used: a member typed it, and anyone can read a locked phone.
	activeCallLabel = "Active Call"
)

// duty is what a unit is doing right now, shown beside its shift.
type duty struct {
	tenCode string // "10-8"; empty when the member has no status set
	call    string // the assigned call's type; empty when on none
}

// dutyKey identifies a member in a community.
type dutyKey struct{ communityID, userID string }

// loadDuty looks up the ten-code and assigned call of every given member, in
// one query each. Only the fields it needs: a community document can be large.
func (s *Service) loadDuty(ctx context.Context, keys map[dutyKey]bool) (map[dutyKey]duty, error) {
	out := make(map[dutyKey]duty, len(keys))
	if len(keys) == 0 || s.Communities == nil || s.Calls == nil {
		return out, nil
	}
	oids := []primitive.ObjectID{}
	communityIDs, userIDs := []string{}, []string{}
	seen := map[string]bool{}
	fields := bson.M{"community.tenCodes": 1}
	for k := range keys {
		// The user id becomes part of a field path, so it must be a plain id.
		if _, err := primitive.ObjectIDFromHex(k.userID); err != nil {
			continue
		}
		oid, err := primitive.ObjectIDFromHex(k.communityID)
		if err != nil {
			continue
		}
		fields["community.members."+k.userID+".tenCodeID"] = 1
		userIDs = append(userIDs, k.userID)
		if !seen[k.communityID] {
			seen[k.communityID] = true
			oids, communityIDs = append(oids, oid), append(communityIDs, k.communityID)
		}
	}
	if len(oids) == 0 {
		return out, nil
	}

	cursor, err := s.Communities.Find(ctx, bson.M{"_id": bson.M{"$in": oids}}, options.Find().SetProjection(fields))
	if err != nil {
		return nil, fmt.Errorf("load unit statuses: %w", err)
	}
	defer cursor.Close(ctx)
	var communities []models.Community
	if err := cursor.All(ctx, &communities); err != nil {
		return nil, fmt.Errorf("read unit statuses: %w", err)
	}
	for i := range communities {
		for userID, member := range communities[i].Details.Members {
			if k := (dutyKey{communities[i].ID.Hex(), userID}); keys[k] {
				out[k] = duty{tenCode: activeTenCode(communities[i].Details.TenCodes, member.TenCodeID)}
			}
		}
	}

	// Newest first, so a unit on two calls shows the one it was sent to last.
	calls, err := s.Calls.Find(ctx, bson.M{
		"call.communityID": bson.M{"$in": communityIDs},
		"call.status":      true,
		"call.assignedTo":  bson.M{"$in": userIDs},
	}, options.Find().
		SetProjection(bson.M{"call.communityID": 1, "call.assignedTo": 1, "call.type": 1}).
		SetSort(bson.M{"_id": -1}))
	if err != nil {
		return nil, fmt.Errorf("load assigned calls: %w", err)
	}
	for i := range calls {
		c := &calls[i].Details
		for _, userID := range c.AssignedTo {
			k := dutyKey{c.CommunityID, userID}
			if d := out[k]; keys[k] && d.call == "" {
				d.call = callLabel(c)
				out[k] = d
			}
		}
	}
	return out, nil
}

// activeTenCode is the code a member has set. An off-duty code is left out: it
// is left over from before the shift, and would contradict "On duty".
func activeTenCode(codes []models.TenCodes, id string) string {
	for _, tc := range codes {
		if tc.ID.Hex() == id {
			if tc.Category == models.TenCodeCategoryOffDuty {
				return ""
			}
			return strings.TrimSpace(tc.Code)
		}
	}
	return ""
}

func callLabel(c *models.CallDetails) string {
	if t := strings.TrimSpace(c.Type); t != "" {
		return t
	}
	return activeCallLabel
}
