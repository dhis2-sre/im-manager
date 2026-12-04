package notification

// swagger:response Notification
type NotificationBody struct {
	// in: body
	Body []NotificationResponse
}

// swagger:parameters markNotificationRead
type _ struct {
	// in: path
	// required: true
	ID uint `json:"id"`
}
