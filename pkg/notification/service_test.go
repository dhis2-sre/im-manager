package notification

import (
	"testing"

	"github.com/dhis2-sre/im-manager/pkg/model"
	"github.com/stretchr/testify/assert"
)

func TestSubjectsOf(t *testing.T) {
	notifications := []model.Notification{
		{ID: 1, Kind: "deployment", Data: `{"deploymentId":7}`},
		{ID: 2, Kind: "deployment", Data: `{"deploymentId":7}`},
		{ID: 3, Kind: "deployment", Data: `{"deploymentId":5}`},
		{ID: 4, Kind: "database-save", Data: `{"databaseId":7}`},
		{ID: 5, Kind: "filestore-backup", Data: `{"databaseId":7}`},
		{ID: 6, Kind: "deployment", Data: `{"deploymentId":9}`, Read: true},
		{ID: 7, Kind: "something-else", Data: `{"deploymentId":9}`},
		{ID: 8, Kind: "deployment", Data: "not json"},
		{ID: 9, Kind: "database-save", Data: `{"status":"started"}`},
	}

	subjects := subjectsOf(notifications)

	assert.Equal(t, map[uint]subject{
		1: {kind: deploymentSubject, id: 7},
		2: {kind: deploymentSubject, id: 7},
		3: {kind: deploymentSubject, id: 5},
		4: {kind: databaseSubject, id: 7},
		5: {kind: databaseSubject, id: 7},
		6: {kind: deploymentSubject, id: 9},
	}, subjects, "a notification whose data names no deployment or database has none")
	assert.Equal(t, []uint{5, 7, 9}, idsOf(subjects, deploymentSubject), "each deployment is looked up once")
	assert.Equal(t, []uint{7}, idsOf(subjects, databaseSubject), "each database is looked up once")
	assert.Empty(t, idsOf(map[uint]subject{}, deploymentSubject))
}
