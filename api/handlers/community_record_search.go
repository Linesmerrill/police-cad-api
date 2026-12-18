package handlers

import (
	"strings"

	"go.mongodb.org/mongo-driver/bson"

	"github.com/linesmerrill/police-cad-api/helpers"
)

// communityRecordSearchMax bounds the search text, so a pasted wall of text
// cannot become a huge regex.
const communityRecordSearchMax = 100

// searchTermChars maps every character a search may contain to its regex-safe
// form. Built from constants only: the term handed to Mongo is assembled from
// these values, never from the request's own string.
var searchTermChars = func() map[rune]string {
	m := map[rune]string{' ': " ", '-': "-", '\'': "'", '_': "_", '.': `\.`}
	const letters = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"
	for i := 0; i < len(letters); i++ {
		m[rune(letters[i])] = letters[i : i+1]
	}
	return m
}()

// searchTerm turns what was typed into a literal, regex-safe search term:
// accents are folded (José -> Jose) and any character outside letters,
// digits, spaces and - ' _ . is dropped. Runs of spaces collapse to one.
func searchTerm(q string) string {
	var b strings.Builder
	n := 0
	lastSpace := true
	for _, r := range helpers.NormalizeForSearch(q) {
		if n >= communityRecordSearchMax {
			break
		}
		v, ok := searchTermChars[r]
		if !ok {
			continue
		}
		if v == " " {
			if lastSpace {
				continue
			}
			lastSpace = true
		} else {
			lastSpace = false
		}
		b.WriteString(v)
		n++
	}
	return strings.TrimSpace(b.String())
}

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
	if strings.TrimSpace(q) == "" {
		return filter
	}
	term := searchTerm(q)
	if term == "" {
		// Only characters a name, plate or serial never has: nothing matches.
		filter["_id"] = bson.M{"$exists": false}
		return filter
	}
	match := func(field, text string) bson.M {
		return bson.M{kind + "." + field: bson.M{"$regex": text, "$options": "i"}}
	}

	var or []bson.M
	switch kind {
	case "civilian":
		// Same fields as POST /api/v2/civilians/search: the accent-folded
		// searchName, with the stored name as the fallback for civilians
		// written before searchName existed.
		or = []bson.M{match("searchName", term), match("name", term)}
		// "First Last" also matches the separate name fields, for records
		// whose combined name was never filled in.
		if parts := strings.Fields(term); len(parts) > 1 {
			or = append(or, bson.M{"$and": []bson.M{
				match("firstName", parts[0]),
				match("lastName", strings.Join(parts[1:], " ")),
			}})
		} else {
			or = append(or, match("firstName", term), match("lastName", term))
		}
	case "vehicle":
		or = []bson.M{match("plate", term), match("vin", term), match("make", term), match("model", term)}
	case "firearm":
		or = []bson.M{match("serialNumber", term), match("name", term), match("weaponType", term)}
	default:
		return filter
	}
	filter["$or"] = or
	return filter
}
