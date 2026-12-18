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
	assert.Contains(t, or, bson.M{"civilian.searchName": bson.M{"$regex": "jose", "$options": "i"}}, "accent-folded and lowercased, like the civilian search")
	assert.Contains(t, or, bson.M{"civilian.name": bson.M{"$regex": "José", "$options": "i"}})
	assert.Contains(t, or, bson.M{"civilian.firstName": bson.M{"$regex": "José", "$options": "i"}})
	assert.Contains(t, or, bson.M{"civilian.lastName": bson.M{"$regex": "José", "$options": "i"}})

	// "First Last" matches records that only have the separate name fields.
	f = communityRecordFilter("civilian", searchCommunity, "John Test Doe")
	assert.Contains(t, f["$or"].([]bson.M), bson.M{"$and": []bson.M{
		{"civilian.firstName": bson.M{"$regex": "John", "$options": "i"}},
		{"civilian.lastName": bson.M{"$regex": "Test Doe", "$options": "i"}},
	}})
}

func TestCommunityRecordFilter_VehiclesAndFirearms(t *testing.T) {
	v := communityRecordFilter("vehicle", searchCommunity, "ABC")["$or"].([]bson.M)
	for _, field := range []string{"plate", "vin", "make", "model"} {
		assert.Contains(t, v, bson.M{"vehicle." + field: bson.M{"$regex": "ABC", "$options": "i"}})
	}
	g := communityRecordFilter("firearm", searchCommunity, "SN-1")["$or"].([]bson.M)
	for _, field := range []string{"serialNumber", "name", "weaponType"} {
		assert.Contains(t, g, bson.M{"firearm." + field: bson.M{"$regex": "SN-1", "$options": "i"}})
	}
}

func TestCommunityRecordFilter_SearchTextIsLiteral(t *testing.T) {
	or := communityRecordFilter("vehicle", searchCommunity, "a.*(b")["$or"].([]bson.M)
	assert.Equal(t, bson.M{"$regex": `a\.\*\(b`, "$options": "i"}, or[0]["vehicle.plate"])

	long := strings.Repeat("é", 300)
	or = communityRecordFilter("firearm", searchCommunity, long)["$or"].([]bson.M)
	got := or[0]["firearm.serialNumber"].(bson.M)["$regex"].(string)
	assert.Equal(t, strings.Repeat("é", communityRecordSearchMax), got, "capped by characters, never mid-character")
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
