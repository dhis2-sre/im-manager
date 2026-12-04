package notification

import (
	"context"
	"log/slog"
	"net/http"

	"github.com/dhis2-sre/im-manager/internal/handler"
	"github.com/dhis2-sre/im-manager/pkg/model"
	"github.com/gin-gonic/gin"
)

type notificationService interface {
	FindByUserID(ctx context.Context, userID uint) ([]model.Notification, error)
	FindSubjects(ctx context.Context, notifications []model.Notification) (Subjects, error)
	MarkRead(ctx context.Context, id, userID uint) error
	MarkAllRead(ctx context.Context, userID uint) error
}

func NewHandler(logger *slog.Logger, service notificationService) Handler {
	return Handler{logger: logger, service: service}
}

type Handler struct {
	logger  *slog.Logger
	service notificationService
}

// swagger:model Notification
type NotificationResponse struct {
	model.Notification
	// SubjectAccessible is false once the deployment or database the notification is about is gone or the user may not open it.
	SubjectAccessible *bool `json:"subjectAccessible,omitempty"`
}

// List notifications. A failed subject lookup only loses subjectAccessible, which a client then
// reads as true, so it is logged and the list is still served.
func (h Handler) List(c *gin.Context) {
	// swagger:route GET /notifications listNotifications
	//
	// List notifications
	//
	// List notifications for the authenticated user, ordered newest first. A notification about a deployment or a database carries subjectAccessible, which is true while it still exists and the user may open it. It is left out when the data names no deployment or database, and when the lookup failed.
	//
	// Security:
	//	oauth2:
	//
	// Responses:
	//	200: []Notification
	//	401: Error
	//	415: Error
	ctx := c.Request.Context()
	user, err := handler.GetUserFromContext(ctx)
	if err != nil {
		_ = c.Error(err)
		return
	}

	notifications, err := h.service.FindByUserID(ctx, user.ID)
	if err != nil {
		_ = c.Error(err)
		return
	}

	subjects, err := h.service.FindSubjects(ctx, notifications)
	if err != nil {
		h.logger.ErrorContext(ctx, "Failed to look up the subjects of notifications", "error", err)
		subjects = Subjects{}
	}

	response := make([]NotificationResponse, len(notifications))
	for i, notification := range notifications {
		response[i] = NotificationResponse{Notification: notification, SubjectAccessible: subjectAccessible(user, subjects, notification)}
	}

	c.JSON(http.StatusOK, response)
}

// subjectAccessible decides access the way GET /deployments/{id} and GET /databases/{id} do, since
// those are what a notification about a deployment or a database leads to.
func subjectAccessible(user *model.User, subjects Subjects, notification model.Notification) *bool {
	var accessible bool
	switch subject := subjects.byNotification[notification.ID]; subject.kind {
	case deploymentSubject:
		deployment, ok := subjects.deployments[subject.id]
		accessible = ok && handler.CanReadDeployment(user, deployment)
	case databaseSubject:
		database, ok := subjects.databases[subject.id]
		accessible = ok && handler.CanAccess(user, database)
	default:
		return nil
	}
	return &accessible
}

// MarkRead marks a notification as read
func (h Handler) MarkRead(c *gin.Context) {
	// swagger:route PUT /notifications/{id}/read markNotificationRead
	//
	// Mark notification as read
	//
	// Mark a notification as read by its id.
	//
	// Security:
	//	oauth2:
	//
	// Responses:
	//	204:
	//	401: Error
	//	404: Error
	//	415: Error
	id, ok := handler.GetPathParameter(c, "id")
	if !ok {
		return
	}

	ctx := c.Request.Context()
	user, err := handler.GetUserFromContext(ctx)
	if err != nil {
		_ = c.Error(err)
		return
	}

	if err := h.service.MarkRead(ctx, id, user.ID); err != nil {
		_ = c.Error(err)
		return
	}

	c.Status(http.StatusNoContent)
}

// MarkAllRead marks all notifications as read
func (h Handler) MarkAllRead(c *gin.Context) {
	// swagger:route PUT /notifications/read-all markAllNotificationsRead
	//
	// Mark all notifications as read
	//
	// Mark all notifications as read for the authenticated user.
	//
	// Security:
	//	oauth2:
	//
	// Responses:
	//	204:
	//	401: Error
	//	415: Error
	ctx := c.Request.Context()
	user, err := handler.GetUserFromContext(ctx)
	if err != nil {
		_ = c.Error(err)
		return
	}

	if err := h.service.MarkAllRead(ctx, user.ID); err != nil {
		_ = c.Error(err)
		return
	}

	c.Status(http.StatusNoContent)
}
