package notification

import (
	"context"
	"encoding/json"
	"slices"

	"github.com/dhis2-sre/im-manager/pkg/model"
)

type Service struct {
	repository *repository
}

func NewService(repository *repository) *Service {
	return &Service{repository: repository}
}

func (s *Service) FindByUserID(ctx context.Context, userID uint) ([]model.Notification, error) {
	return s.repository.findByUserID(ctx, userID)
}

func (s *Service) MarkRead(ctx context.Context, id, userID uint) error {
	return s.repository.markRead(ctx, id, userID)
}

func (s *Service) MarkAllRead(ctx context.Context, userID uint) error {
	return s.repository.markAllRead(ctx, userID)
}

type subjectKind int

const (
	noSubject subjectKind = iota
	deploymentSubject
	databaseSubject
)

// subject is the deployment or database a notification is about, as named in its data.
type subject struct {
	kind subjectKind
	id   uint
}

// subjectOf reads the subject from the data of the kinds published by the deployment and database
// packages. Any other kind, or data without an id, has no subject.
func subjectOf(notification model.Notification) subject {
	var kind subjectKind
	switch notification.Kind {
	case "deployment":
		kind = deploymentSubject
	case "database-save", "filestore-backup":
		kind = databaseSubject
	default:
		return subject{}
	}

	var data struct {
		DeploymentID uint `json:"deploymentId"`
		DatabaseID   uint `json:"databaseId"`
	}
	if err := json.Unmarshal([]byte(notification.Data), &data); err != nil {
		return subject{}
	}

	id := data.DatabaseID
	if kind == deploymentSubject {
		id = data.DeploymentID
	}
	if id == 0 {
		return subject{}
	}
	return subject{kind: kind, id: id}
}

// subjectsOf reads the subjects of the notifications that have one, by notification id.
func subjectsOf(notifications []model.Notification) map[uint]subject {
	subjects := map[uint]subject{}
	for _, notification := range notifications {
		if subject := subjectOf(notification); subject.kind != noSubject {
			subjects[notification.ID] = subject
		}
	}
	return subjects
}

// idsOf returns the distinct ids of the subjects of the given kind in ascending order.
func idsOf(subjects map[uint]subject, kind subjectKind) []uint {
	var ids []uint
	for _, subject := range subjects {
		if subject.kind == kind {
			ids = append(ids, subject.id)
		}
	}
	slices.Sort(ids)
	return slices.Compact(ids)
}

// Subjects are the subjects of notifications by notification id, and the deployments and databases
// among them that still exist by their own id, with only the columns access is decided on.
type Subjects struct {
	byNotification map[uint]subject
	deployments    map[uint]*model.Deployment
	databases      map[uint]*model.Database
}

// FindSubjects looks up the subjects of the notifications with at most one query per kind of subject.
func (s *Service) FindSubjects(ctx context.Context, notifications []model.Notification) (Subjects, error) {
	subjects := Subjects{
		byNotification: subjectsOf(notifications),
		deployments:    map[uint]*model.Deployment{},
		databases:      map[uint]*model.Database{},
	}

	if ids := idsOf(subjects.byNotification, deploymentSubject); len(ids) > 0 {
		deployments, err := s.repository.findDeployments(ctx, ids)
		if err != nil {
			return Subjects{}, err
		}
		for i := range deployments {
			subjects.deployments[deployments[i].ID] = &deployments[i]
		}
	}

	if ids := idsOf(subjects.byNotification, databaseSubject); len(ids) > 0 {
		databases, err := s.repository.findDatabases(ctx, ids)
		if err != nil {
			return Subjects{}, err
		}
		for i := range databases {
			subjects.databases[databases[i].ID] = &databases[i]
		}
	}

	return subjects, nil
}
