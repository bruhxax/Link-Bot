package handler

import (
	"context"
	"html"
	"log/slog"
	"strings"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"

	"link-bot/internal/config"
	"link-bot/internal/database"
	"link-bot/utils"
)

func (h Handler) CreateCustomerIfNotExistMiddleware(next bot.HandlerFunc) bot.HandlerFunc {
	return func(ctx context.Context, b *bot.Bot, update *models.Update) {
		var telegramId int64
		var langCode string
		if update.Message != nil {
			telegramId = update.Message.From.ID
			langCode = update.Message.From.LanguageCode
		} else if update.CallbackQuery != nil {
			telegramId = update.CallbackQuery.From.ID
			langCode = update.CallbackQuery.From.LanguageCode
		}
		existingCustomer, err := h.customerRepository.FindByTelegramId(ctx, telegramId)
		if err != nil {
			slog.Error("error finding customer by telegram id", "error", err)
			return
		}

		if existingCustomer == nil {
			existingCustomer, err = h.customerRepository.Create(ctx, &database.Customer{
				TelegramID: telegramId,
				Language:   langCode,
			})
			if err != nil {
				slog.Error("error creating customer", "error", err)
				return
			}
		} else {
			updates := map[string]interface{}{
				"language": langCode,
			}

			err = h.customerRepository.UpdateFields(ctx, existingCustomer.ID, updates)
			if err != nil {
				slog.Error("Error updating customer", "error", err)
				return
			}
		}
		var username string
		if update.Message != nil && update.Message.From != nil {
			username = update.Message.From.Username
		} else if update.CallbackQuery != nil {
			username = update.CallbackQuery.From.Username
		}
		if err := h.customerRepository.UpdateTelegramUsername(ctx, existingCustomer.ID, username); err != nil {
			slog.Error("error updating Telegram username", "error", err)
			return
		}

		if update.CallbackQuery != nil && update.CallbackQuery.Data == CallbackVerifyChannel {
			next(ctx, b, update)
			return
		}

		verified, err := h.maybeAutoVerifyRequiredChannelSubscription(ctx, b, existingCustomer)
		if err != nil {
			slog.Error("required channel verification failed", "telegramId", utils.MaskHalfInt64(existingCustomer.TelegramID), "error", err)
			h.answerRequiredChannelSubscriptionCallback(ctx, b, update.CallbackQuery, langCode, "required_channel_subscription_check_failed")
			h.showRequiredChannelSubscriptionPromptForUpdate(ctx, b, update, langCode)
			return
		}
		if !verified {
			h.answerRequiredChannelSubscriptionCallback(ctx, b, update.CallbackQuery, langCode, "required_channel_subscription_required_notice")
			h.showRequiredChannelSubscriptionPromptForUpdate(ctx, b, update, langCode)
			return
		}

		next(ctx, b, update)
	}
}

func (h Handler) SuspiciousUserFilterMiddleware(next bot.HandlerFunc) bot.HandlerFunc {
	return func(ctx context.Context, b *bot.Bot, update *models.Update) {
		if update == nil {
			return
		}
		var userID int64
		var chatID int64
		var langCode string

		if update.Message != nil {
			if update.Message.From == nil {
				return
			}
			userID = update.Message.From.ID
			chatID = update.Message.Chat.ID
			langCode = update.Message.From.LanguageCode
		} else if update.CallbackQuery != nil {
			var accessible bool
			chatID, accessible = callbackMessageChatID(update.CallbackQuery)
			if !accessible {
				_, _ = b.AnswerCallbackQuery(ctx, &bot.AnswerCallbackQueryParams{
					CallbackQueryID: update.CallbackQuery.ID,
					Text:            "Меню больше недоступно. Откройте его заново.",
					ShowAlert:       true,
				})
				return
			}
			userID = update.CallbackQuery.From.ID
			langCode = update.CallbackQuery.From.LanguageCode
		} else {
			next(ctx, b, update)
			return
		}

		if h.runtimeSettings != nil && h.runtimeSettings.Maintenance().Enabled && !h.isAdminTelegramID(userID) {
			h.showMaintenance(ctx, b, update, chatID, userID, langCode)
			return
		}

		blocked := config.GetBlockedTelegramIds()[userID]
		blockedReason := ""
		if !blocked {
			customer, findErr := h.customerRepository.FindByTelegramId(ctx, userID)
			if findErr != nil {
				slog.Error("error checking dynamic user block", "error", findErr, "userId", utils.MaskHalfInt64(userID))
				return
			}
			blocked = customer != nil && customer.IsBlocked
			if blocked && customer.BlockedReason != nil {
				blockedReason = strings.TrimSpace(*customer.BlockedReason)
			}
		}
		if blocked {
			slog.Warn("blocked user by telegram id", "userId", utils.MaskHalfInt64(userID))
			message := h.translation.GetText(langCode, "access_denied")
			if blockedReason != "" {
				message += "\n\n<b>Причина:</b> " + html.EscapeString(blockedReason)
			}
			_, err := b.SendMessage(ctx, &bot.SendMessageParams{
				ChatID:    chatID,
				Text:      message,
				ParseMode: models.ParseModeHTML,
			})
			if err != nil {
				slog.Error("error sending blocked user message", "error", err)
			}
			return
		}

		if config.GetWhitelistedTelegramIds()[userID] {
			slog.Info("whitelisted user allowed", "userId", utils.MaskHalfInt64(userID))
			next(ctx, b, update)
			return
		}

		next(ctx, b, update)
	}
}

func callbackMessageChatID(callback *models.CallbackQuery) (int64, bool) {
	if callback == nil || callback.Message.Message == nil {
		return 0, false
	}
	return callback.Message.Message.Chat.ID, true
}
