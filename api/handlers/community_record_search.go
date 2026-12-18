package handlers

import (
	"regexp"
	"strings"

	"go.mongodb.org/mongo-driver/bson"

	"github.com/linesmerrill/police-cad-api/helpers"
)

// communityRecordSearchMax bounds the search text, so a pasted wall of text
// cannot become a huge regex.
const communityRecordSearchMax = 100

// communityRecordFilter is the Mongo filter behind GET
// /api/v2/community/{communityId}/{civilians|vehicles|firearms}: every record
// in the community, narrowed by ?q= when it is given.
//
// The search runs over the whole community on the server. Pickers used to
// fetch one capped page and filter it in the browser, so in a large community
// most records could never be found.
//
// kind is "civilian", "vehicle" or "firearm", the record's top-level key.
func communityRecordFilter(kind, communityID, q string) bson.M {
	filter := bson.M{kind + ".activeCommunityID": communityID}
	q = strings.TrimSpace(q)
	if q == "" {
		return filter
	}
	if r := []rune(q); len(r) > communityRecordSearchMax {
		q = string(r[:communityRecordSearchMax])
	}
	match := func(field, text string) bson.M {
		return bson.M{kind + "." + field: bson.M{"$regex": regexp.QuoteMeta(text), "$options": "i"}}
	}

	var or []bson.M
	switch kind {
	case "civilian":
		// Same match as POST /api/v2/civilians/search: the accent-folded
		// searchName, with the stored name as the fallback for civilians
		// written before searchName existed.
		or = []bson.M{
			match("searchName", helpers.NormalizeForSearch(q)),
			match("name", q),
		}
		// "First Last" also matches the separate name fields, for records
		// whose combined name was never filled in.
		if parts := strings.Fields(q); len(parts) > 1 {
			or = append(or, bson.M{"$and": []bson.M{
				match("firstName", parts[0]),
				match("lastName", strings.Join(parts[1:], " ")),
			}})
		} else {
			or = append(or, match("firstName", q), match("lastName", q))
		}
	case "vehicle":
		or = []bson.M{match("plate", q), match("vin", q), match("make", q), match("model", q)}
	case "firearm":
		or = []bson.M{match("serialNumber", q), match("name", q), match("weaponType", q)}
	default:
		return filter
	}
	filter["$or"] = or
	return filter
}
