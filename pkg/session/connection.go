package session

import (
	"errors"
	"fmt"
	"net/http"

	"github.com/google/uuid"
	"github.com/jumpserver/koko/sdk-go/model"
	"github.com/jumpserver/koko/sdk-go/service"
)

// NewConnectionInfo assigns the Core identity before any remote creation, so
// callers can track and compensate a creation whose response is lost.
func NewConnectionInfo(token *model.ConnectToken, remoteAddr string, loginFrom, kind model.LabelField) (model.Session, error) {
	id, err := uuid.NewRandom()
	if err != nil {
		return model.Session{}, errors.New("secure_random_unavailable")
	}
	info := token.CreateSession(remoteAddr, loginFrom, kind)
	info.ID = id.String()
	return info, nil
}

// BindConnection attaches the connection's login approval and required face
// monitor to an existing Core session. Ticket association remains best effort,
// while failure to join required monitoring must stop the connection. The caller
// owns session registration and cleanup, including durable cleanup when needed.
func BindConnection(client *service.JMService, sessionID string, token *model.ConnectToken, onTicketError func(error)) error {
	if token.Ticket != nil {
		if err := client.CreateSessionTicketRelation(sessionID, token.Ticket.ID); err != nil && onTicketError != nil {
			onTicketError(err)
		}
	}
	if token.FaceMonitorToken == "" {
		return nil
	}
	return client.JoinFaceMonitor(service.JoinFaceMonitorRequest{
		FaceMonitorToken: token.FaceMonitorToken,
		SessionId:        sessionID,
	})
}

// FinishIfOpen applies the close only while Core still considers the session open.
func FinishIfOpen(client *service.JMService, id string, fields map[string]any) error {
	fields["is_finished"] = true
	resp, err := client.Call(http.MethodPatch, fmt.Sprintf(service.SessionDetailURL, id), fields, nil, map[string]string{"is_finished": "false"})
	if resp != nil && resp.StatusCode == http.StatusNotFound {
		return nil // Already closed or absent.
	}
	return err
}
