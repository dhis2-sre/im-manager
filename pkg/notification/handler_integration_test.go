package notification_test

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"sync/atomic"
	"testing"

	"github.com/dhis2-sre/im-manager/pkg/inttest"
	"github.com/dhis2-sre/im-manager/pkg/model"
	"github.com/dhis2-sre/im-manager/pkg/notification"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestListSubjectAccessible(t *testing.T) {
	t.Parallel()

	db := inttest.SetupDB(t)

	member := model.Group{Name: "member", Hostname: "member"}
	administered := model.Group{Name: "administered", Hostname: "administered"}
	other := model.Group{Name: "other", Hostname: "other"}
	administrators := model.Group{Name: model.AdministratorGroupName, Hostname: model.AdministratorGroupName}
	require.NoError(t, db.Create([]*model.Group{&member, &administered, &other, &administrators}).Error)

	owner := model.User{Email: "owner@dhis2.org"}
	require.NoError(t, db.Create(&owner).Error)

	createDeployment := func(name, groupName string, preset bool) uint {
		created := model.Deployment{Name: name, GroupName: groupName, UserID: owner.ID, Preset: preset}
		require.NoError(t, db.Create(&created).Error)
		return created.ID
	}
	createDatabase := func(name, groupName string) uint {
		created := model.Database{Name: name, GroupName: groupName, Slug: name, Type: "database", UserID: owner.ID}
		require.NoError(t, db.Create(&created).Error)
		return created.ID
	}

	deploymentInMember := createDeployment("in-member", member.Name, false)
	deploymentInAdministered := createDeployment("in-administered", administered.Name, false)
	deploymentInOther := createDeployment("in-other", other.Name, false)
	preset := createDeployment("preset", member.Name, true)
	deletedDeployment := createDeployment("deleted", member.Name, false)
	require.NoError(t, db.Delete(&model.Deployment{}, deletedDeployment).Error)

	databaseInMember := createDatabase("in-member.sql.gz", member.Name)
	databaseInAdministered := createDatabase("in-administered.sql.gz", administered.Name)
	databaseInOther := createDatabase("in-other.sql.gz", other.Name)
	deletedDatabase := createDatabase("deleted.sql.gz", member.Name)
	require.NoError(t, db.Delete(&model.Database{}, deletedDatabase).Error)

	notifications := map[string]model.Notification{}
	create := func(name, kind, data string, read bool) {
		notification := model.Notification{UserID: owner.ID, GroupName: member.Name, Kind: kind, Data: data, Read: read}
		require.NoError(t, db.Create(&notification).Error)
		notifications[name] = notification
	}
	notify := func(name, kind, data string) {
		create(name, kind, data, false)
	}
	deployment := func(id uint) string {
		return fmt.Sprintf(`{"status":"success","deploymentId":%d,"deploymentName":"name"}`, id)
	}
	database := func(id uint) string {
		return fmt.Sprintf(`{"status":"success","databaseId":%d,"databaseName":"name"}`, id)
	}
	notify("deploymentInMember", "deployment", deployment(deploymentInMember))
	notify("deploymentInAdministered", "deployment", deployment(deploymentInAdministered))
	notify("deploymentInOther", "deployment", deployment(deploymentInOther))
	notify("preset", "deployment", deployment(preset))
	notify("deletedDeployment", "deployment", deployment(deletedDeployment))
	notify("databaseInMember", "database-save", database(databaseInMember))
	notify("filestoreInMember", "filestore-backup", database(databaseInMember))
	notify("databaseInAdministered", "database-save", database(databaseInAdministered))
	notify("databaseInOther", "filestore-backup", database(databaseInOther))
	notify("deletedDatabase", "database-save", database(deletedDatabase))
	notify("unknownKind", "something-else", database(databaseInMember))
	notify("malformedData", "deployment", "not json")
	notify("missingId", "database-save", `{"status":"started"}`)
	create("readDeploymentInMember", "deployment", deployment(deploymentInMember), true)

	deploymentsOnly := model.User{Email: "deployments-only@dhis2.org", EmailToken: uuid.New()}
	withoutNotifications := model.User{Email: "without-notifications@dhis2.org", EmailToken: uuid.New()}
	require.NoError(t, db.Create([]*model.User{&deploymentsOnly, &withoutNotifications}).Error)
	require.NoError(t, db.Create(&model.Notification{UserID: deploymentsOnly.ID, GroupName: member.Name, Kind: "deployment", Data: deployment(deploymentInMember)}).Error)

	var queries atomic.Int64
	require.NoError(t, db.Callback().Query().After("gorm:query").Register("count_queries", func(*gorm.DB) {
		queries.Add(1)
	}))

	logger := slog.New(slog.NewTextHandler(os.Stdout, nil))
	service := notification.NewService(notification.NewRepository(db))

	listAs := func(t *testing.T, user *model.User, handler notification.Handler) ([]notification.NotificationResponse, int64) {
		t.Helper()

		client := inttest.SetupHTTPServer(t, func(engine *gin.Engine) {
			authenticator := func(c *gin.Context) {
				c.Request = c.Request.WithContext(model.NewContextWithUser(c.Request.Context(), user))
			}
			notification.Routes(engine, authenticator, handler)
		})

		before := queries.Load()
		var listed []notification.NotificationResponse
		client.GetJSON(t, "/notifications", &listed)
		return listed, queries.Load() - before
	}

	list := func(t *testing.T, user *model.User) map[string]*bool {
		t.Helper()

		listed, queryCount := listAs(t, user, notification.NewHandler(logger, service))
		assert.Equal(t, int64(3), queryCount, "the notifications, then one query for deployments and one for databases")

		ids := map[uint]*bool{}
		for _, notification := range listed {
			ids[notification.ID] = notification.SubjectAccessible
		}
		accessible := map[string]*bool{}
		for name, notification := range notifications {
			subjectAccessible, ok := ids[notification.ID]
			require.True(t, ok, "notification %q is listed", name)
			accessible[name] = subjectAccessible
		}
		return accessible
	}

	t.Run("OnlyTheKindsOfSubjectsListedAreQueried", func(t *testing.T) {
		handler := notification.NewHandler(logger, service)

		listed, queryCount := listAs(t, &model.User{ID: deploymentsOnly.ID, Groups: []model.Group{member}}, handler)
		require.Len(t, listed, 1)
		assert.Equal(t, new(true), listed[0].SubjectAccessible)
		assert.Equal(t, int64(2), queryCount, "the notifications and the deployments, with no database to look up")

		listed, queryCount = listAs(t, &model.User{ID: withoutNotifications.ID}, handler)
		assert.Empty(t, listed)
		assert.Equal(t, int64(1), queryCount, "the notifications, with no subject to look up")
	})

	t.Run("AFailedLookupStillListsTheNotifications", func(t *testing.T) {
		user := &model.User{ID: owner.ID, Groups: []model.Group{member}}

		listed, _ := listAs(t, user, notification.NewHandler(logger, failingSubjects{service}))

		assert.Len(t, listed, len(notifications), "every notification is still listed")
		for _, notification := range listed {
			assert.Nil(t, notification.SubjectAccessible, "notification %d leaves subjectAccessible out", notification.ID)
		}
	})

	yes, no := new(true), new(false)

	t.Run("MemberAndGroupAdministrator", func(t *testing.T) {
		user := &model.User{ID: owner.ID, Groups: []model.Group{member}, AdminGroups: []model.Group{administered}}

		accessible := list(t, user)

		assert.Equal(t, map[string]*bool{
			"deploymentInMember":       yes,
			"deploymentInAdministered": no,
			"deploymentInOther":        no,
			"preset":                   no,
			"deletedDeployment":        no,
			"databaseInMember":         yes,
			"filestoreInMember":        yes,
			"databaseInAdministered":   yes,
			"databaseInOther":          no,
			"deletedDatabase":          no,
			"unknownKind":              nil,
			"malformedData":            nil,
			"missingId":                nil,
			"readDeploymentInMember":   yes,
		}, accessible)
	})

	t.Run("Administrator", func(t *testing.T) {
		user := &model.User{ID: owner.ID, Groups: []model.Group{administrators}}

		accessible := list(t, user)

		assert.Equal(t, map[string]*bool{
			"deploymentInMember":       yes,
			"deploymentInAdministered": yes,
			"deploymentInOther":        yes,
			"preset":                   no,
			"deletedDeployment":        no,
			"databaseInMember":         yes,
			"filestoreInMember":        yes,
			"databaseInAdministered":   yes,
			"databaseInOther":          yes,
			"deletedDatabase":          no,
			"unknownKind":              nil,
			"malformedData":            nil,
			"missingId":                nil,
			"readDeploymentInMember":   yes,
		}, accessible)
	})
}

// failingSubjects lists notifications as the service does but fails to look up their subjects.
type failingSubjects struct {
	*notification.Service
}

func (failingSubjects) FindSubjects(context.Context, []model.Notification) (notification.Subjects, error) {
	return notification.Subjects{}, errors.New("subject lookup failed")
}
