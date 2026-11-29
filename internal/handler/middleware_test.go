package handler

import (
	"testing"

	"github.com/go-telegram/bot/models"
)

func TestCallbackMessageChatID(t *testing.T) {
	for _, tc := range []struct {
		name     string
		callback *models.CallbackQuery
		chatID   int64
		ok       bool
	}{
		{name: "missing callback"},
		{name: "inline callback", callback: &models.CallbackQuery{InlineMessageID: "inline"}},
		{name: "inaccessible message", callback: &models.CallbackQuery{Message: models.MaybeInaccessibleMessage{InaccessibleMessage: &models.InaccessibleMessage{Chat: models.Chat{ID: 42}}}}},
		{name: "accessible message", callback: &models.CallbackQuery{Message: models.MaybeInaccessibleMessage{Message: &models.Message{Chat: models.Chat{ID: 42}}}}, chatID: 42, ok: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			chatID, ok := callbackMessageChatID(tc.callback)
			if chatID != tc.chatID || ok != tc.ok {
				t.Fatalf("callbackMessageChatID() = (%d, %t), want (%d, %t)", chatID, ok, tc.chatID, tc.ok)
			}
		})
	}
}
