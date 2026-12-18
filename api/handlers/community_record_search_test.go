package handlers

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gorilla/mux"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/primitive"

	"github.com/linesmerrill/police-cad-api/databases/mocks"
	"github.com/linesmerrill/police-cad-api/models"
)

const searchCommunity = "community-under-test"

func TestCommunityRecordFilter_NoSearchIsTheWholeCommunity(t *testing.T) {
	for _, kind := range []string{"civilian", "vehicle", "firearm"} {
		assert.Equal(t, bson.M{kind + ".activeCommunityID": searchCommunity},
			communityRecordFilter(kind, searchCommunity, ""))
		assert.Equal(t, bson.M{kind + ".activeCommunityID": searchCommunity},
			communityRecordFilter(kind, searchCommunity, "   "), "blank search is no search")
	}
}

func TestCommunityRecordFilter_CivilianNames(t *testing.T) {
	f := communityRecordFilter("civilian", searchCommunity, "José")
	assert.Equal(t, searchCommunity, f["civilian.activeCommunityID"], "search stays inside the community")
	or := f["$or"].([]bson.M)
	for _, field := range []string{"searchName", "name", "firstName", "lastName"} {
		assert.Contains(t, or, bson.M{"civilian." + field: bson.M{"$regex": "jose", "$options": "i"}}, field)
	}

	// "First Last" matches records that only have the separate name fields.
	f = communityRecordFilter("civilian", searchCommunity, "John  Test Doe")
	assert.Contains(t, f["$or"].([]bson.M), bson.M{"$and": []bson.M{
		{"civilian.firstName": bson.M{"$regex": "john", "$options": "i"}},
		{"civilian.lastName": bson.M{"$regex": "test doe", "$options": "i"}},
	}})
}

func TestCommunityRecordFilter_VehiclesAndFirearms(t *testing.T) {
	v := communityRecordFilter("vehicle", searchCommunity, "ABC")["$or"].([]bson.M)
	for _, field := range []string{"plate", "vin", "make", "model"} {
		assert.Contains(t, v, bson.M{"vehicle." + field: bson.M{"$regex": "abc", "$options": "i"}})
	}
	g := communityRecordFilter("firearm", searchCommunity, "SN-1")["$or"].([]bson.M)
	for _, field := range []string{"serialNumber", "name", "weaponType"} {
		assert.Contains(t, g, bson.M{"firearm." + field: bson.M{"$regex": "sn-1", "$options": "i"}})
	}
}

func TestSearchTerm_IsALiteralBuiltFromSafeCharacters(t *testing.T) {
	cases := map[string]string{
		"José":                "jose",
		"O'Brien":             "o'brien",
		"Mary-Jane  Watson":   "mary-jane watson",
		"St. John":            `st\. john`,
		"a.*(b)+?[x]{2}$^|\\": `a\.bx2`,
		"  plate 123  ":       "plate 123",
		"bad\x00name":         "badname",
		"$where":              "where",
	}
	for in, want := range cases {
		assert.Equal(t, want, searchTerm(in), in)
	}
	assert.Equal(t, strings.Repeat("e", communityRecordSearchMax), searchTerm(strings.Repeat("é", 300)), "capped at 100 characters")
}

func TestCommunityRecordFilter_SymbolsOnlyMatchNothing(t *testing.T) {
	f := communityRecordFilter("civilian", searchCommunity, "%$#@!")
	assert.Equal(t, bson.M{"civilian.activeCommunityID": searchCommunity, "_id": bson.M{"$exists": false}}, f)
}

// The list endpoints pass ?q= to both the count and the page query.
func TestCommunityListEndpoints_SearchTheServer(t *testing.T) {
	type tc struct {
		name, kind, path string
		run              func(Community, http.ResponseWriter, *http.Request)
		setup            func(*Community, *bson.M, *bson.M)
	}
	cases := []tc{
		{
			name: "civilians", kind: "civilian", path: "civilians",
			run: func(c Community, w http.ResponseWriter, r *http.Request) { c.GetCommunityCiviliansHandlerV2(w, r) },
			setup: func(c *Community, count, find *bson.M) {
				db := &mocks.CivilianDatabase{}
				db.On("CountDocuments", mock.Anything, mock.Anything).Run(func(a mock.Arguments) { *count = a.Get(1).(bson.M) }).Return(int64(1), nil)
				db.On("Find", mock.Anything, mock.Anything, mock.Anything).Run(func(a mock.Arguments) { *find = a.Get(1).(bson.M) }).Return([]models.Civilian{{ID: primitive.NewObjectID()}}, nil)
				c.CDB = db
			},
		},
		{
			name: "vehicles", kind: "vehicle", path: "vehicles",
			run: func(c Community, w http.ResponseWriter, r *http.Request) { c.GetCommunityVehiclesHandlerV2(w, r) },
			setup: func(c *Community, count, find *bson.M) {
				db := &mocks.VehicleDatabase{}
				db.On("CountDocuments", mock.Anything, mock.Anything).Run(func(a mock.Arguments) { *count = a.Get(1).(bson.M) }).Return(int64(1), nil)
				db.On("Find", mock.Anything, mock.Anything, mock.Anything).Run(func(a mock.Arguments) { *find = a.Get(1).(bson.M) }).Return([]models.Vehicle{{ID: primitive.NewObjectID()}}, nil)
				c.VDB = db
			},
		},
		{
			name: "firearms", kind: "firearm", path: "firearms",
			run: func(c Community, w http.ResponseWriter, r *http.Request) { c.GetCommunityFirearmsHandlerV2(w, r) },
			setup: func(c *Community, count, find *bson.M) {
				db := &mocks.FirearmDatabase{}
				db.On("CountDocuments", mock.Anything, mock.Anything).Run(func(a mock.Arguments) { *count = a.Get(1).(bson.M) }).Return(int64(1), nil)
				db.On("Find", mock.Anything, mock.Anything, mock.Anything).Run(func(a mock.Arguments) { *find = a.Get(1).(bson.M) }).Return([]models.Firearm{{ID: primitive.NewObjectID()}}, nil)
				c.FDB = db
			},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var count, find bson.M
			h := Community{UDB: &mocks.UserDatabase{}}
			c.setup(&h, &count, &find)

			req := httptest.NewRequest("GET", "/api/v2/community/"+searchCommunity+"/"+c.path+"?q=smith&page=1&limit=50", nil)
			req = mux.SetURLVars(req, map[string]string{"communityId": searchCommunity})
			rr := httptest.NewRecorder()
			c.run(h, rr, req)

			assert.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
			want := communityRecordFilter(c.kind, searchCommunity, "smith")
			assert.Equal(t, want, count)
			assert.Equal(t, want, find)

			var body map[string]interface{}
			assert.NoError(t, json.Unmarshal(rr.Body.Bytes(), &body))
			assert.Len(t, body[c.path], 1, "results are under %q", c.path)
			assert.Equal(t, float64(1), body["pagination"].(map[string]interface{})["totalCount"])
		})
	}
}
