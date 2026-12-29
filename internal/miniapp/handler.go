package miniapp

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"io/fs"
	"log/slog"
	"math"
	"net"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v4"

	"link-bot/internal/adminnotify"
	"link-bot/internal/broadcast"
	"link-bot/internal/cache"
	"link-bot/internal/config"
	"link-bot/internal/database"
	"link-bot/internal/integrations"
	"link-bot/internal/notification"
	"link-bot/internal/operations"
	"link-bot/internal/payment"
	"link-bot/internal/paymentchannel"
	planbook "link-bot/internal/plans"
	"link-bot/internal/remnawave"
	"link-bot/internal/runtimeconfig"
	"link-bot/internal/translation"
	"link-bot/internal/webauth"
	"link-bot/internal/webpush"
	"link-bot/utils"
)

//go:embed static/* static/assets/*
var embeddedStatic embed.FS

var (
	promoPurchaseLocks            sync.Map
	adminSubscriptionRebindLock   sync.Mutex
	telegramGiftUsernamePattern   = regexp.MustCompile(`^[a-z0-9_]{5,32}$`)
	trialDeviceFingerprintPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{32,128}$`)
	recurringPhonePattern         = regexp.MustCompile(`^\+[1-9][0-9]{7,14}$`)
)

type Handler struct {
	abuseMu                 sync.Mutex
	abuseSnapshot           abuseSnapshot
	abuseScanning           bool
	torrentAlertRepository  torrentAlertRepository
	userActivityRepository  userActivityRepository
	activitySettingsMu      sync.Mutex
	adminActivityRepository adminActivityRepository
	administratorRepository administratorLookup
	themePresetRepository   themePresetStore
	customerRepository      *database.CustomerRepository
	purchaseRepository      *database.PurchaseRepository
	subscriptionRepository  *database.SubscriptionRepository
	promoCodeRepository     *database.PromoCodeRepository
	referralRepository      *database.ReferralRepository
	partnerRepository       *database.PartnerRepository
	walletRepository        *database.WalletRepository
	supportRepository       *database.SupportRepository
	reviewRepository        *database.ReviewRepository
	paymentService          *payment.PaymentService
	remnawaveClient         *remnawave.Client
	telegramBot             *bot.Bot
	staticFS                fs.FS
	assetVersion            string
	publicBaseURL           string
	cabinetBaseURL          string
	adminBaseURL            string
	rateLimiter             *requestRateLimiter
	channelSubCache         *cache.Cache
	runtimeSettings         *runtimeconfig.Service
	errorReporter           *operations.Reporter
	broadcastService        *broadcast.Service
	subscriptionService     *notification.SubscriptionService
	integrationSettings     *integrations.Service
	translation             *translation.Manager
	logoUploadDir           string
	webLogin                *webauth.Service
	webPush                 *webpush.Service
	webPushNotifier         adminnotify.Notifier
	realtime                *realtimeHub
	landingNodesMu          sync.Mutex
	landingNodes            []landingNodePayload
	landingNodesCheckedAt   time.Time
	landingNodesAvailable   bool
	landingReviewsMu        sync.Mutex
	landingReviews          []database.PublicReview
	landingReviewsCheckedAt time.Time
	adminStatus             adminStatusInfo
	overviewPanel           overviewPanelCache
	overviewRevenue         overviewRevenueCache
}

func lockPromoPurchase(code string) func() {
	normalized := database.NormalizePromoCode(code)
	if normalized == "" {
		return func() {}
	}

	actual, _ := promoPurchaseLocks.LoadOrStore(normalized, &sync.Mutex{})
	mu := actual.(*sync.Mutex)
	mu.Lock()
	return mu.Unlock
}

type authRequest struct {
	InitData        string `json:"initData"`
	LoginData       string `json:"loginData"`
	TelegramIDToken string `json:"telegramIdToken"`
	GoogleIDToken   string `json:"googleIdToken"`
}

type bootstrapResponse struct {
	Brand           brandPayload                      `json:"brand"`
	User            userPayload                       `json:"user"`
	Subscription    subscriptionPayload               `json:"subscription"`
	Subscriptions   subscriptionsPayload              `json:"subscriptions"`
	Trial           trialPayload                      `json:"trial"`
	Referral        referralPayload                   `json:"referral"`
	Wallet          walletPayload                     `json:"wallet"`
	Reviews         reviewsPayload                    `json:"reviews"`
	Servers         serversPayload                    `json:"servers"`
	Support         supportPayload                    `json:"support"`
	Payments        paymentsPayload                   `json:"payments"`
	GiftReceipt     *giftReceiptPayload               `json:"giftReceipt,omitempty"`
	Admin           *adminPayload                     `json:"admin,omitempty"`
	Plans           []planPayload                     `json:"plans"`
	PaymentMethods  []paymentMethodPayload            `json:"paymentMethods"`
	PaymentChannels map[string]paymentchannel.Catalog `json:"paymentChannels"`
	P2P             *p2pPaymentPayload                `json:"p2p,omitempty"`
	Links           linksPayload                      `json:"links"`
	Meta            metaPayload                       `json:"meta"`
	Runtime         runtimeconfig.Settings            `json:"runtime"`
}

type giftReceiptPayload struct {
	PurchaseID        int64  `json:"purchaseId"`
	RecipientUsername string `json:"recipientUsername"`
	PlanLabel         string `json:"planLabel"`
	ShareURL          string `json:"shareUrl"`
	Delivered         bool   `json:"delivered"`
	Message           string `json:"message"`
}

type brandPayload struct {
	Name    string `json:"name"`
	LogoURL string `json:"logoUrl"`
}

type pwaManifest struct {
	Name            string            `json:"name"`
	ShortName       string            `json:"short_name"`
	Description     string            `json:"description"`
	ID              string            `json:"id"`
	StartURL        string            `json:"start_url"`
	Scope           string            `json:"scope"`
	Display         string            `json:"display"`
	BackgroundColor string            `json:"background_color"`
	ThemeColor      string            `json:"theme_color"`
	Orientation     string            `json:"orientation"`
	Icons           []pwaManifestIcon `json:"icons"`
}

type pwaManifestIcon struct {
	Source  string `json:"src"`
	Sizes   string `json:"sizes"`
	Type    string `json:"type,omitempty"`
	Purpose string `json:"purpose"`
}

type userPayload struct {
	ID             int64  `json:"id"`
	FirstName      string `json:"firstName"`
	Username       string `json:"username"`
	PanelUsername  string `json:"panelUsername,omitempty"`
	PhotoURL       string `json:"photoUrl,omitempty"`
	LanguageCode   string `json:"languageCode"`
	AuthProvider   string `json:"authProvider"`
	Email          string `json:"email,omitempty"`
	GoogleEmail    string `json:"googleEmail,omitempty"`
	GoogleLinked   bool   `json:"googleLinked"`
	TelegramLinked bool   `json:"telegramLinked"`
}

type subscriptionPayload struct {
	DeviceManagement         bool                         `json:"deviceManagement"`
	DeviceTrafficUserManaged bool                         `json:"deviceTrafficUserManaged"`
	BlockedDevices           []devicePayload              `json:"blockedDevices"`
	StateLoaded              bool                         `json:"stateLoaded"`
	Status                   string                       `json:"status"`
	DaysLeft                 int                          `json:"daysLeft"`
	PlanMonths               int                          `json:"planMonths,omitempty"`
	PlanDays                 int                          `json:"planDays,omitempty"`
	PlanLabel                string                       `json:"planLabel,omitempty"`
	IsTrial                  bool                         `json:"isTrial,omitempty"`
	UserID                   int64                        `json:"userId,omitempty"`
	UserUUID                 string                       `json:"userUuid,omitempty"`
	ExpiresAt                string                       `json:"expiresAt,omitempty"`
	SubscriptionLink         string                       `json:"subscriptionLink,omitempty"`
	HasAccessLink            bool                         `json:"hasAccessLink"`
	TrafficUsedBytes         int64                        `json:"trafficUsedBytes"`
	TrafficLimitBytes        int64                        `json:"trafficLimitBytes"`
	DeviceUsedCount          int                          `json:"deviceUsedCount"`
	DeviceLimitCount         int                          `json:"deviceLimitCount"`
	Devices                  []devicePayload              `json:"devices"`
	DevicesLoaded            bool                         `json:"devicesLoaded"`
	DeviceTrafficRules       []planbook.DeviceTrafficRule `json:"deviceTrafficRules,omitempty"`
	DeviceTrafficEnforced    bool                         `json:"deviceTrafficEnforced"`
}

type subscriptionsPayload struct {
	ActiveID int64                     `json:"activeId"`
	Maximum  int                       `json:"maximum"`
	Items    []subscriptionItemPayload `json:"items"`
}

type subscriptionItemPayload struct {
	ID        int64  `json:"id"`
	Name      string `json:"name"`
	Position  int    `json:"position"`
	IsPrimary bool   `json:"isPrimary"`
	IsActive  bool   `json:"isActive"`
	Status    string `json:"status"`
	ExpiresAt string `json:"expiresAt,omitempty"`
}

type devicePayload struct {
	Paused             bool   `json:"paused"`
	Blocked            bool   `json:"blocked"`
	BlockedAt          string `json:"blockedAt,omitempty"`
	CanSetTrafficLimit bool   `json:"canSetTrafficLimit"`
	TrafficUsedBytes   *int64 `json:"trafficUsedBytes,omitempty"`
	TrafficLimitBytes  *int64 `json:"trafficLimitBytes,omitempty"`
	Slot               int    `json:"slot,omitempty"`
	Hwid               string `json:"hwid"`
	Platform           string `json:"platform,omitempty"`
	OSVersion          string `json:"osVersion,omitempty"`
	DeviceModel        string `json:"deviceModel,omitempty"`
	UserAgent          string `json:"userAgent,omitempty"`
	CreatedAt          string `json:"createdAt,omitempty"`
	UpdatedAt          string `json:"updatedAt,omitempty"`
}

type trialPayload struct {
	Enabled  bool `json:"enabled"`
	Eligible bool `json:"eligible"`
	Days     int  `json:"days"`
}

type referralPayload struct {
	Enabled             bool                                 `json:"enabled"`
	Count               int                                  `json:"count"`
	TrialCount          int                                  `json:"trialCount"`
	PurchaseCount       int                                  `json:"purchaseCount"`
	BonusDays           int                                  `json:"bonusDays"`
	BonusTrafficBytes   int64                                `json:"bonusTrafficBytes"`
	TrialReward         runtimeconfig.ReferralRewardSettings `json:"trialReward"`
	PurchaseReward      runtimeconfig.ReferralRewardSettings `json:"purchaseReward"`
	RewardEveryPurchase bool                                 `json:"rewardEveryPurchase"`
	ShareURL            string                               `json:"shareUrl,omitempty"`
	InviteURL           string                               `json:"inviteUrl,omitempty"`
}

type walletPayload struct {
	BalanceCents           int64                         `json:"balanceCents"`
	Currency               string                        `json:"currency"`
	PaymentsEnabled        bool                          `json:"paymentsEnabled"`
	WithdrawalsEnabled     bool                          `json:"withdrawalsEnabled"`
	MinimumWithdrawalCents int64                         `json:"minimumWithdrawalCents"`
	Transactions           []database.BalanceTransaction `json:"transactions"`
	Withdrawals            []database.BalanceWithdrawal  `json:"withdrawals"`
}

type reviewsPayload struct {
	Rewards            runtimeconfig.ReviewRewardSettings `json:"rewards"`
	Count              int                                `json:"count"`
	Average            float64                            `json:"average"`
	CanCreate          bool                               `json:"canCreate"`
	RewardDays         int                                `json:"rewardDays"`
	RewardTrafficBytes int64                              `json:"rewardTrafficBytes"`
	Items              []reviewItemPayload                `json:"items"`
	MyReview           *reviewItemPayload                 `json:"myReview,omitempty"`
}

type reviewItemPayload struct {
	RewardPromoCode      string `json:"rewardPromoCode,omitempty"`
	RewardPromoStatus    string `json:"rewardPromoStatus,omitempty"`
	RewardPromoExpiresAt string `json:"rewardPromoExpiresAt,omitempty"`
	ID                   int64  `json:"id"`
	Username             string `json:"username"`
	Rating               int    `json:"rating"`
	Comment              string `json:"comment"`
	CreatedAt            string `json:"createdAt"`
	RewardGranted        bool   `json:"rewardGranted,omitempty"`
	IsMine               bool   `json:"isMine,omitempty"`
}

type serversPayload struct {
	Items []serverNodePayload `json:"items"`
}

type paymentsPayload struct {
	Enabled               bool                       `json:"enabled"`
	HasPaymentMethod      bool                       `json:"hasPaymentMethod"`
	AutoPaymentEnabled    bool                       `json:"autoPaymentEnabled"`
	AutoPaymentPlanMonths int                        `json:"autoPaymentPlanMonths,omitempty"`
	Method                *savedPaymentMethodPayload `json:"method,omitempty"`
	History               []paymentHistoryPayload    `json:"history"`
}

type adminPayload struct {
	Access       adminAccess                  `json:"access"`
	PromoCodes   []promoCodePayload           `json:"promoCodes"`
	Settings     runtimeconfig.Settings       `json:"settings"`
	Events       []database.OperationalEvent  `json:"events"`
	Integrations []integrations.ProviderView  `json:"integrations"`
	Squads       remnawave.SquadCatalog       `json:"squads"`
	Withdrawals  []database.BalanceWithdrawal `json:"withdrawals"`
}

type adminSubscriptionPayload struct {
	ID                int64  `json:"id"`
	UserUUID          string `json:"userUuid,omitempty"`
	Username          string `json:"username"`
	CurrentTelegramID *int64 `json:"currentTelegramId,omitempty"`
	Status            string `json:"status"`
	ExpiresAt         string `json:"expiresAt,omitempty"`
	SubscriptionLink  string `json:"subscriptionLink,omitempty"`
}

type adminSubscriptionTargetPayload struct {
	TelegramID int64                                `json:"telegramId"`
	Maximum    int                                  `json:"maximum"`
	CanAdd     bool                                 `json:"canAdd"`
	Items      []adminSubscriptionTargetItemPayload `json:"items"`
}

type adminSubscriptionTargetItemPayload struct {
	ID            int64  `json:"id"`
	Name          string `json:"name"`
	Position      int    `json:"position"`
	IsPrimary     bool   `json:"isPrimary"`
	Status        string `json:"status"`
	ExpiresAt     string `json:"expiresAt,omitempty"`
	MatchesSource bool   `json:"matchesSource"`
}

type promoCodePayload struct {
	IsPersonal      bool   `json:"isPersonal,omitempty"`
	IsActive        bool   `json:"isActive"`
	UpdatedAt       string `json:"updatedAt,omitempty"`
	ID              int64  `json:"id"`
	Code            string `json:"code"`
	DiscountPercent int    `json:"discountPercent"`
	RewardType      string `json:"rewardType"`
	RewardValue     int    `json:"rewardValue"`
	RewardTrafficGB int    `json:"rewardTrafficGb"`
	ExpiresAt       string `json:"expiresAt,omitempty"`
	MaxRedemptions  int    `json:"maxRedemptions,omitempty"`
	RedemptionCount int    `json:"redemptionCount"`
	Status          string `json:"status"`
	CreatedAt       string `json:"createdAt"`
}

type savedPaymentMethodPayload struct {
	Title    string `json:"title"`
	Provider string `json:"provider,omitempty"`
	Pending  bool   `json:"pending,omitempty"`
	Type     string `json:"type,omitempty"`
	SavedAt  string `json:"savedAt,omitempty"`
	Demo     bool   `json:"demo,omitempty"`
}

type paymentHistoryPayload struct {
	ID                 int64   `json:"id"`
	Months             int     `json:"months"`
	Days               int     `json:"days,omitempty"`
	PlanLabel          string  `json:"planLabel"`
	Amount             float64 `json:"amount"`
	Currency           string  `json:"currency"`
	Status             string  `json:"status"`
	InvoiceType        string  `json:"invoiceType"`
	PaymentMethodTitle string  `json:"paymentMethodTitle,omitempty"`
	IsAutoPayment      bool    `json:"isAutoPayment"`
	CreatedAt          string  `json:"createdAt"`
	PaidAt             string  `json:"paidAt,omitempty"`
}

type serverNodePayload struct {
	ID          string `json:"id,omitempty"`
	Name        string `json:"name"`
	Address     string `json:"address,omitempty"`
	CountryCode string `json:"countryCode,omitempty"`
	Online      bool   `json:"online"`
	Hidden      bool   `json:"hidden,omitempty"`
}

type paymentMethodPayload struct {
	ID                 string `json:"id"`
	RecurringSupported bool   `json:"recurringSupported,omitempty"`
	RecurringMaxMonths int    `json:"recurringMaxMonths,omitempty"`
}

type p2pPaymentPayload struct {
	Destinations      []p2pDestinationPayload `json:"destinations"`
	FooterText        string                  `json:"footerText"`
	SenderLabel       string                  `json:"senderLabel"`
	SenderPlaceholder string                  `json:"senderPlaceholder"`
}

type p2pDestinationPayload struct {
	ID          string `json:"id"`
	Title       string `json:"title"`
	Details     string `json:"details"`
	Description string `json:"description,omitempty"`
}

type supportPayload struct {
	IsAdmin        bool                   `json:"isAdmin"`
	OpenTickets    []supportTicketPayload `json:"openTickets"`
	HistoryTickets []supportTicketPayload `json:"historyTickets"`
}

type supportTicketPayload struct {
	OperatorName      string `json:"operatorName,omitempty"`
	ID                int64  `json:"id"`
	Subject           string `json:"subject"`
	Preview           string `json:"preview"`
	Status            string `json:"status"`
	UpdatedAt         string `json:"updatedAt"`
	CreatedAt         string `json:"createdAt"`
	UnreadCount       int    `json:"unreadCount"`
	CustomerName      string `json:"customerName,omitempty"`
	CustomerUsername  string `json:"customerUsername,omitempty"`
	SubscriptionLabel string `json:"subscriptionLabel,omitempty"`
}

type supportMessagePayload struct {
	ID         int64                     `json:"id"`
	AuthorRole string                    `json:"authorRole"`
	Body       string                    `json:"body"`
	Attachment *supportAttachmentPayload `json:"attachment,omitempty"`
	CreatedAt  string                    `json:"createdAt"`
}

type supportAttachmentPayload struct {
	Type      string `json:"type"`
	MIME      string `json:"mime"`
	Name      string `json:"name"`
	SizeBytes int64  `json:"sizeBytes"`
}

type supportThreadPayload struct {
	CanClaim   bool                    `json:"canClaim"`
	CanRelease bool                    `json:"canRelease"`
	CanHandoff bool                    `json:"canHandoff"`
	HandedOff  bool                    `json:"handedOff"`
	AIThinking bool                    `json:"aiThinking"`
	Ticket     supportTicketPayload    `json:"ticket"`
	Messages   []supportMessagePayload `json:"messages"`
	CanReply   bool                    `json:"canReply"`
	CanClose   bool                    `json:"canClose"`
}

type planPayload struct {
	ID                    string                       `json:"id"`
	Name                  string                       `json:"name,omitempty"`
	Months                int                          `json:"months"`
	Days                  int                          `json:"days,omitempty"`
	PriceRub              int                          `json:"priceRub"`
	OriginalPriceRub      int                          `json:"originalPriceRub,omitempty"`
	DiscountEndsAt        string                       `json:"discountEndsAt,omitempty"`
	PriceStars            int                          `json:"priceStars"`
	FreeOneTime           bool                         `json:"freeOneTime,omitempty"`
	TrafficLimitBytes     int64                        `json:"trafficLimitBytes"`
	DeviceLimitCount      int                          `json:"deviceLimitCount"`
	DeviceTrafficRules    []planbook.DeviceTrafficRule `json:"deviceTrafficRules,omitempty"`
	DeviceTrafficEnforced bool                         `json:"deviceTrafficEnforced"`
	Variant               string                       `json:"variant,omitempty"`
	SavingsPercent        int                          `json:"savingsPercent"`
	Recommended           bool                         `json:"recommended"`
	Wide                  bool                         `json:"wide,omitempty"`
	TitleRU               string                       `json:"titleRu,omitempty"`
	TitleEN               string                       `json:"titleEn,omitempty"`
}

type linksPayload struct {
	Support string `json:"support,omitempty"`
	Channel string `json:"channel,omitempty"`
}

type metaPayload struct {
	DaysInMonth            int    `json:"daysInMonth,omitempty"`
	Now                    string `json:"now"`
	BotURL                 string `json:"botUrl,omitempty"`
	MiniAppURL             string `json:"miniAppUrl,omitempty"`
	GoogleClientID         string `json:"googleClientId,omitempty"`
	StarsNeedPriorPurchase bool   `json:"starsNeedPriorPurchase"`
}

type purchaseRequest struct {
	PaymentChannel     string `json:"paymentChannel,omitempty"`
	PlanID             string `json:"planId,omitempty"`
	DevicePackID       string `json:"devicePackId,omitempty"`
	TrafficPackID      string `json:"trafficPackId,omitempty"`
	DeviceOnly         bool   `json:"deviceOnly,omitempty"`
	TrafficOnly        bool   `json:"trafficOnly,omitempty"`
	Months             int    `json:"months"`
	PaymentMethod      string `json:"paymentMethod"`
	AgreementAccepted  bool   `json:"agreementAccepted"`
	RecurringConsent   bool   `json:"recurringConsent,omitempty"`
	RecurringPhone     string `json:"recurringPhone,omitempty"`
	PromoCode          string `json:"promoCode,omitempty"`
	P2PDestinationID   string `json:"p2pDestinationId,omitempty"`
	P2PSenderReference string `json:"p2pSenderReference,omitempty"`
	ReturnTarget       string `json:"returnTarget,omitempty"`
	ReceiptEmail       string `json:"receiptEmail,omitempty"`
}

type giftPurchaseRequest struct {
	InlineGiftID       string `json:"inlineGiftId,omitempty"`
	PaymentChannel     string `json:"paymentChannel,omitempty"`
	Username           string `json:"username"`
	PlanID             string `json:"planId"`
	Months             int    `json:"months"`
	PaymentMethod      string `json:"paymentMethod"`
	PromoCode          string `json:"promoCode,omitempty"`
	P2PDestinationID   string `json:"p2pDestinationId,omitempty"`
	P2PSenderReference string `json:"p2pSenderReference,omitempty"`
	ReturnTarget       string `json:"returnTarget,omitempty"`
	ReceiptEmail       string `json:"receiptEmail,omitempty"`
}

type giftSeenRequest struct {
	PurchaseID int64 `json:"purchaseId"`
}

type giftTestRequest struct {
	Kind    string                                    `json:"kind"`
	Message runtimeconfig.TelegramGiftMessageSettings `json:"message"`
}

type purchaseActionRequest struct {
	PurchaseID int64 `json:"purchaseId"`
}

type subscriptionSelectRequest struct {
	ID int64 `json:"id"`
}

type subscriptionNameRequest struct {
	ID   int64  `json:"id,omitempty"`
	Name string `json:"name"`
}

type subscriptionDeleteRequest struct {
	ID int64 `json:"id"`
}

type purchaseResponse struct {
	Action     string `json:"action"`
	URL        string `json:"url"`
	PurchaseID int64  `json:"purchaseId"`
}

type purchaseActionResponse struct {
	Status string `json:"status"`
}

type supportCreateRequest struct {
	Subject string `json:"subject"`
	Message string `json:"message"`
}

type supportTicketRequest struct {
	TicketID int64 `json:"ticketId"`
}

type supportSendRequest struct {
	TicketID int64  `json:"ticketId"`
	Message  string `json:"message"`
}

type deviceDeleteRequest struct {
	UserID   int64  `json:"userId"`
	UserUUID string `json:"userUuid"`
	Hwid     string `json:"hwid"`
}

type autoPaymentToggleRequest struct {
	Enabled bool `json:"enabled"`
}

type reviewCreateRequest struct {
	Rating  int    `json:"rating"`
	Comment string `json:"comment"`
}

type reviewDeleteRequest struct {
	ID int64 `json:"id"`
}

type promoCodeApplyRequest struct {
	Code string `json:"code"`
}

type promoCodeCreateRequest struct {
	Code            string `json:"code"`
	DiscountPercent int    `json:"discountPercent"`
	RewardType      string `json:"rewardType"`
	RewardValue     int    `json:"rewardValue"`
	RewardTrafficGB int    `json:"rewardTrafficGb"`
	ExpiresAt       string `json:"expiresAt"`
	MaxRedemptions  int    `json:"maxRedemptions"`
}

type promoCodeDeleteRequest struct {
	ID int64 `json:"id"`
}

type adminSubscriptionFindRequest struct {
	Query string `json:"query"`
}

type adminSubscriptionRebindRequest struct {
	UserID               int64  `json:"userId"`
	UserUUID             string `json:"userUuid"`
	SubscriptionLink     string `json:"subscriptionLink"`
	TargetTelegramID     int64  `json:"targetTelegramId"`
	TargetSubscriptionID int64  `json:"targetSubscriptionId"`
}

type adminSubscriptionTargetRequest struct {
	UserID           int64  `json:"userId"`
	UserUUID         string `json:"userUuid"`
	SubscriptionLink string `json:"subscriptionLink"`
	TargetTelegramID int64  `json:"targetTelegramId"`
}

type adminSettingsUpdateRequest struct {
	Section  string                 `json:"section"`
	Settings runtimeconfig.Settings `json:"settings"`
}

type adminEventResolveRequest struct {
	ID int64 `json:"id"`
}

type adminIntegrationUpdateRequest struct {
	Provider string            `json:"provider"`
	Enabled  bool              `json:"enabled"`
	Fields   map[string]string `json:"fields"`
}

type adminMoyNalogRetryRequest struct {
	PurchaseID int64 `json:"purchaseId"`
}

type adminMoyNalogPayload struct {
	Integration *integrations.ProviderView `json:"integration,omitempty"`
	Receipts    []database.MoyNalogReceipt `json:"receipts"`
}

type googleLinkRequest struct {
	GoogleIDToken string `json:"googleIdToken"`
}

type walletWithdrawalRequest struct {
	AmountRub     float64 `json:"amountRub"`
	PayoutDetails string  `json:"payoutDetails"`
}

type adminWithdrawalResolveRequest struct {
	ID      int64 `json:"id"`
	Approve bool  `json:"approve"`
}

type adminWebPushSubscriptionRequest struct {
	Endpoint       string   `json:"endpoint"`
	ExpirationTime *float64 `json:"expirationTime"`
	Keys           struct {
		P256DH string `json:"p256dh"`
		Auth   string `json:"auth"`
	} `json:"keys"`
}

type adminWebPushUnsubscribeRequest struct {
	Endpoint string `json:"endpoint"`
}

const (
	reviewRewardDays           = 2
	reviewRewardTrafficBytes   = int64(20 * 1024 * 1024 * 1024)
	reviewListLimit            = 100
	adminRebindPendingWindow   = 24 * time.Hour
	supportNotificationTimeout = 20 * time.Second
)

func NewHandler(
	customerRepository *database.CustomerRepository,
	purchaseRepository *database.PurchaseRepository,
	promoCodeRepository *database.PromoCodeRepository,
	referralRepository *database.ReferralRepository,
	partnerRepository *database.PartnerRepository,
	walletRepository *database.WalletRepository,
	supportRepository *database.SupportRepository,
	reviewRepository *database.ReviewRepository,
	paymentService *payment.PaymentService,
	remnawaveClient *remnawave.Client,
	telegramBot *bot.Bot,
	broadcastService *broadcast.Service,
	subscriptionService *notification.SubscriptionService,
	runtimeSettings *runtimeconfig.Service,
	errorReporter *operations.Reporter,
	integrationSettings *integrations.Service,
	subscriptionRepository *database.SubscriptionRepository,
	translationManager *translation.Manager,
	webLogin *webauth.Service,
) *Handler {
	staticFS, err := fs.Sub(embeddedStatic, "static")
	if err != nil {
		panic(err)
	}
	assetVersion, err := staticAssetVersion(staticFS)
	if err != nil {
		panic(err)
	}

	handler := &Handler{
		customerRepository:     customerRepository,
		purchaseRepository:     purchaseRepository,
		subscriptionRepository: subscriptionRepository,
		promoCodeRepository:    promoCodeRepository,
		referralRepository:     referralRepository,
		partnerRepository:      partnerRepository,
		walletRepository:       walletRepository,
		supportRepository:      supportRepository,
		reviewRepository:       reviewRepository,
		paymentService:         paymentService,
		remnawaveClient:        remnawaveClient,
		telegramBot:            telegramBot,
		broadcastService:       broadcastService,
		subscriptionService:    subscriptionService,
		staticFS:               staticFS,
		assetVersion:           assetVersion,
		publicBaseURL:          config.PublicBaseURL(),
		cabinetBaseURL:         config.CabinetBaseURL(),
		adminBaseURL:           config.AdminBaseURL(),
		rateLimiter:            newRequestRateLimiter(),
		channelSubCache:        cache.NewCache(30 * time.Minute),
		runtimeSettings:        runtimeSettings,
		errorReporter:          errorReporter,
		integrationSettings:    integrationSettings,
		translation:            translationManager,
		logoUploadDir:          config.MediaUploadDir(),
		webLogin:               webLogin,
		realtime:               newRealtimeHub(),
	}
	if broadcastService != nil {
		broadcastService.SetAudienceResolver(handler.broadcastTelegramRecipients)
	}
	recoverCtx, recoverCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer recoverCancel()
	if err := customerRepository.RecoverEmailBroadcast(recoverCtx); err != nil {
		slog.Warn("recover email broadcast failed", "error", err)
	}
	if handler.remnawaveClient != nil {
		handler.panelCatalog(false, "")
	}
	return handler
}

func (h *Handler) SetWebPushService(service *webpush.Service) {
	if h != nil {
		h.webPush = service
		h.webPushNotifier = service
	}
}

func (h *Handler) Register(mux *http.ServeMux) {
	fileServer := http.FileServer(http.FS(h.staticFS))

	mux.HandleFunc("/", h.serveRoot)
	mux.HandleFunc("/admin", h.serveAdminEntry)
	mux.HandleFunc("/admin/", h.serveAdminEntry)
	mux.HandleFunc("/mini-app", h.serveIndex)
	mux.HandleFunc("/mini-app/open-app", h.serveAppOpener)
	mux.HandleFunc("/mini-app/payment-return", h.handlePaymentReturnRedirect)
	mux.HandleFunc("/mini-app/google/callback", h.serveGoogleLinkCallback)
	mux.HandleFunc("/mini-app/manifest.webmanifest", h.serveManifest)
	mux.HandleFunc("/mini-app/uploads/", h.serveUploadedLogo)
	mux.HandleFunc("/mini-app/support-media/", h.serveSupportMedia)
	mux.HandleFunc("/mini-app/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/mini-app/" {
			h.serveIndex(w, r)
			return
		}

		setStaticHeaders(w, r, h.assetVersion)
		if r.URL.Path == "/mini-app/sw.js" {
			w.Header().Set("Service-Worker-Allowed", "/")
		}
		r.URL.Path = path.Clean(strings.TrimPrefix(r.URL.Path, "/mini-app"))
		fileServer.ServeHTTP(w, r)
	})

	mux.HandleFunc("/api/site/landing", h.handleLandingData)
	mux.HandleFunc("/api/site/protection", h.handleLandingProtection)
	mux.HandleFunc("/api/mini-app/admin/interactive/nodes", h.withSession(h.handleInteractiveNodes))
	mux.HandleFunc("/api/remnawave/webhook", h.handleRemnawaveSecurityWebhook)
	mux.HandleFunc("/api/mini-app/public-config", h.handlePublicConfig)
	mux.HandleFunc("/api/mini-app/auth/telegram/qr/start", h.handleStartTelegramQRLogin)
	mux.HandleFunc("/api/mini-app/auth/telegram/qr/status", h.handleTelegramQRLoginStatus)
	mux.HandleFunc("/api/mini-app/auth/email/start", h.handleStartEmailAuth)
	mux.HandleFunc("/api/mini-app/auth/email/verify", h.handleVerifyEmailAuth)
	mux.HandleFunc("/api/mini-app/auth/email/link/start", h.withSession(h.handleStartEmailLink))
	mux.HandleFunc("/api/mini-app/auth/email/link/verify", h.withSession(h.handleVerifyEmailLink))
	mux.HandleFunc("/api/mini-app/auth/telegram/link", h.withSession(h.handleLinkTelegramIdentity))
	mux.HandleFunc("/api/mini-app/bootstrap", h.withSession(h.handleBootstrap))
	mux.HandleFunc("/api/mini-app/subscription/state", h.withSession(h.handleSubscriptionState))
	mux.HandleFunc("/api/mini-app/realtime", h.withSession(h.handleRealtime))
	mux.HandleFunc("/api/mini-app/subscriptions/select", h.withSession(h.handleSelectSubscription))
	mux.HandleFunc("/api/mini-app/subscriptions/create", h.withSession(h.handleCreateSubscription))
	mux.HandleFunc("/api/mini-app/subscriptions/rename", h.withSession(h.handleRenameSubscription))
	mux.HandleFunc("/api/mini-app/subscriptions/delete", h.withSession(h.handleDeleteSubscription))
	mux.HandleFunc("/api/mini-app/auth/google/link/start", h.withSession(h.handleStartGoogleLink))
	mux.HandleFunc("/api/mini-app/auth/google/link/complete", h.handleCompleteGoogleLink)
	mux.HandleFunc("/api/mini-app/auth/google/link", h.withSession(h.handleLinkGoogle))
	mux.HandleFunc("/api/mini-app/trial/activate", h.withSession(h.handleActivateTrial))
	mux.HandleFunc("/api/mini-app/purchase", h.withSession(h.handleCreatePurchaseV2))
	mux.HandleFunc("/api/mini-app/partner/me", h.withSession(h.handlePartnerMe))
	mux.HandleFunc("/api/mini-app/partner/apply", h.withSession(h.handlePartnerApply))
	mux.HandleFunc("/api/mini-app/wallet/withdraw", h.withSession(h.handleWalletWithdraw))
	mux.HandleFunc("/api/mini-app/gifts/purchase", h.withSession(h.handleCreateGiftPurchase))
	mux.HandleFunc("/api/mini-app/gifts/seen", h.withSession(h.handleGiftSeen))
	mux.HandleFunc("/api/mini-app/purchase/cancel", h.withSession(h.handleCancelPurchase))
	mux.HandleFunc("/api/mini-app/promocode/apply", h.withSession(h.handleApplyPromoCode))
	mux.HandleFunc("/api/mini-app/promocode/redeem", h.withSession(h.handleRedeemPromoCode))
	mux.HandleFunc("/api/mini-app/payments/autopay", h.withSession(h.handleToggleAutoPayment))
	mux.HandleFunc("/api/mini-app/payments/remove-method", h.withSession(h.handleRemovePaymentMethod))
	mux.HandleFunc("/api/mini-app/devices/delete", h.withSession(h.handleDeleteDeviceExact))
	mux.HandleFunc("/api/mini-app/devices/control", h.withSession(h.handleControlDevice))
	mux.HandleFunc("/api/mini-app/reviews/create", h.withSession(h.handleCreateReview))
	mux.HandleFunc("/api/mini-app/admin/reviews/rewards", h.withSession(h.handleAdminReviewRewards))
	mux.HandleFunc("/api/mini-app/reviews/reward/retry", h.withSession(h.handleRetryReviewReward))
	mux.HandleFunc("/api/mini-app/admin/reviews/delete", h.withSession(h.handleAdminDeleteReview))
	mux.HandleFunc("/api/mini-app/admin/promocodes/create", h.withSession(h.handleAdminCreatePromoCode))
	mux.HandleFunc("/api/mini-app/admin/promocodes/validate", h.withSession(h.handleAdminValidatePromoCode))
	mux.HandleFunc("/api/mini-app/admin/promocodes/delete", h.withSession(h.handleAdminDeletePromoCode))
	mux.HandleFunc("/api/mini-app/admin/promocodes/update", h.withSession(h.handleAdminUpdatePromoSettings))
	mux.HandleFunc("/api/mini-app/admin/subscriptions/find", h.withSession(h.handleAdminFindSubscription))
	mux.HandleFunc("/api/mini-app/admin/subscriptions/find/refresh", h.withSession(h.handleAdminFindSubscription))
	mux.HandleFunc("/api/mini-app/admin/subscriptions/target", h.withSession(h.handleAdminSubscriptionTarget))
	mux.HandleFunc("/api/mini-app/admin/subscriptions/target/refresh", h.withSession(h.handleAdminSubscriptionTarget))
	mux.HandleFunc("/api/mini-app/admin/subscriptions/rebind", h.withSession(h.handleAdminRebindSubscription))
	mux.HandleFunc("/api/mini-app/admin/settings/update", h.withSession(h.handleAdminSettingsUpdate))
	mux.HandleFunc("/api/mini-app/admin/appearance/presets", h.withSession(h.handleAdminThemePresets))
	mux.HandleFunc("/api/mini-app/admin/appearance/presets/list", h.withSession(h.handleAdminThemePresets))
	mux.HandleFunc("/api/mini-app/admin/appearance/presets/export", h.withSession(h.handleAdminThemePresets))
	mux.HandleFunc("/api/mini-app/theme-download", h.handleThemeDownload)
	mux.HandleFunc("/api/mini-app/admin/payments/channels", h.withSession(h.handleAdminPaymentChannels))
	mux.HandleFunc("/api/mini-app/admin/servers/visibility", h.withSession(h.handleAdminServerVisibility))
	mux.HandleFunc("/api/mini-app/admin/wallet/withdrawal/resolve", h.withSession(h.handleAdminWithdrawalResolve))
	mux.HandleFunc("/api/mini-app/admin/referrals", h.withSession(h.handleAdminReferrals))
	mux.HandleFunc("/api/mini-app/admin/logo/upload", h.withSession(h.handleAdminLogoUpload, "multipart/form-data"))
	mux.HandleFunc("/api/mini-app/admin/payments/logo/upload", h.withSession(h.handleAdminPaymentLogoUpload, "multipart/form-data"))
	mux.HandleFunc("/api/mini-app/admin/favicon/upload", h.withSession(h.handleAdminFaviconUpload, "multipart/form-data"))
	mux.HandleFunc("/api/mini-app/admin/banner/upload", h.withSession(h.handleAdminBannerUpload, "multipart/form-data"))
	mux.HandleFunc("/api/mini-app/admin/cursor/upload", h.withSession(h.handleAdminCursorUpload, "multipart/form-data"))
	mux.HandleFunc("/api/mini-app/admin/broadcast/audience", h.withSession(h.handleAdminBroadcastAudience))
	mux.HandleFunc("/api/mini-app/admin/content/pinned/state", h.withSession(h.handleAdminPinnedMessage))
	mux.HandleFunc("/api/mini-app/admin/content/pinned/capture", h.withSession(h.handleAdminPinnedMessage))
	mux.HandleFunc("/api/mini-app/admin/content/pinned/cancel", h.withSession(h.handleAdminPinnedMessage))
	mux.HandleFunc("/api/mini-app/admin/content/pinned/toggle", h.withSession(h.handleAdminPinnedMessage))
	mux.HandleFunc("/api/mini-app/admin/content/pinned/preview", h.withSession(h.handleAdminPinnedMessage))
	mux.HandleFunc("/api/mini-app/admin/content/pinned/retry", h.withSession(h.handleAdminPinnedMessage))
	mux.HandleFunc("/api/mini-app/admin/broadcast/audience/options", h.withSession(h.handleAdminBroadcastAudienceOptions))
	mux.HandleFunc("/api/mini-app/admin/background/upload", h.withSession(h.handleAdminBackgroundUpload, "multipart/form-data"))
	mux.HandleFunc("/api/mini-app/admin/background/import", h.withSession(h.handleAdminBackgroundImport))
	mux.HandleFunc("/api/mini-app/admin/reminders/test", h.withSession(h.handleAdminReminderTest))
	mux.HandleFunc("/api/mini-app/admin/content/test", h.withSession(h.handleAdminContentTest))
	mux.HandleFunc("/api/mini-app/admin/success/test", h.withSession(h.handleAdminSuccessTest))
	mux.HandleFunc("/api/mini-app/admin/payment-notifications/test", h.withSession(h.handleAdminPaymentNotificationTest))
	mux.HandleFunc("/api/mini-app/admin/gifts/test", h.withSession(h.handleAdminGiftTest))
	mux.HandleFunc("/api/mini-app/admin/events/resolve", h.withSession(h.handleAdminEventResolve))
	mux.HandleFunc("/api/mini-app/admin/smtp/settings", h.withSession(h.handleAdminSMTP))
	mux.HandleFunc("/api/mini-app/admin/smtp/update", h.withSession(h.handleAdminSMTP))
	mux.HandleFunc("/api/mini-app/admin/smtp/check", h.withSession(h.handleAdminSMTP))
	mux.HandleFunc("/api/mini-app/admin/smtp/test", h.withSession(h.handleAdminSMTP))
	mux.HandleFunc("/api/mini-app/admin/integrations/update", h.withSession(h.handleAdminIntegrationUpdate))
	mux.HandleFunc("/api/mini-app/admin/ai/settings", h.withSession(h.handleAdminAI))
	mux.HandleFunc("/api/mini-app/admin/ai/models", h.withSession(h.handleAdminAI))
	mux.HandleFunc("/api/mini-app/admin/ai/update", h.withSession(h.handleAdminAI))
	mux.HandleFunc("/api/mini-app/admin/ai/toggle", h.withSession(h.handleAdminAI))
	mux.HandleFunc("/api/mini-app/admin/moynalog/state", h.withSession(h.handleAdminMoyNalogState))
	mux.HandleFunc("/api/mini-app/admin/moynalog/test", h.withSession(h.handleAdminMoyNalogTest))
	mux.HandleFunc("/api/mini-app/admin/moynalog/retry", h.withSession(h.handleAdminMoyNalogRetry))
	mux.HandleFunc("/api/mini-app/admin/finance", h.withSession(h.handleAdminFinance))
	mux.HandleFunc("/api/mini-app/admin/overview", h.withSession(h.handleAdminOverview))
	mux.HandleFunc("/api/mini-app/admin/analytics", h.withSession(h.handleAdminAnalytics))
	mux.HandleFunc("/api/mini-app/admin/status", h.withSession(h.handleAdminStatus))
	mux.HandleFunc("/api/mini-app/admin/bot/update", h.withSession(h.handleAdminBotUpdate))
	mux.HandleFunc("/api/mini-app/admin/bot/update/status", h.withSession(h.handleAdminBotUpdateStatus))
	mux.HandleFunc("/api/mini-app/admin/partners/state", h.withSession(h.handleAdminPartnersState))
	mux.HandleFunc("/api/mini-app/admin/partners/review", h.withSession(h.handleAdminPartnerReview))
	mux.HandleFunc("/api/mini-app/admin/partners/create", h.withSession(h.handleAdminPartnerCreate))
	mux.HandleFunc("/api/mini-app/admin/partners/update", h.withSession(h.handleAdminPartnerUpdate))
	mux.HandleFunc("/api/mini-app/admin/partners/delete", h.withSession(h.handleAdminPartnerDelete))
	mux.HandleFunc("/api/mini-app/admin/push/state", h.withSession(h.handleAdminWebPushState))
	mux.HandleFunc("/api/mini-app/admin/push/subscribe", h.withSession(h.handleAdminWebPushSubscribe))
	mux.HandleFunc("/api/mini-app/admin/push/unsubscribe", h.withSession(h.handleAdminWebPushUnsubscribe))
	mux.HandleFunc("/api/mini-app/admin/push/test", h.withSession(h.handleAdminWebPushTest))
	for _, action := range []string{"list", "save", "remove"} {
		mux.HandleFunc("/api/mini-app/admin/administrators/"+action, h.withSession(h.handleAdministrators))
	}
	mux.HandleFunc("/api/mini-app/admin/administrators/logs", h.withSession(h.handleAdminActivity))
	mux.HandleFunc("/api/mini-app/admin/users/search", h.withSession(h.handleAdminUsersSearch))
	mux.HandleFunc("/api/mini-app/admin/torrents/reports", h.withSession(h.handleAdminTorrentReports))
	mux.HandleFunc("/api/mini-app/admin/abuses/scan", h.withSession(h.handleAdminAbuseScan))
	mux.HandleFunc("/api/mini-app/admin/users/activity", h.withSession(h.handleAdminUserActivity))
	mux.HandleFunc("/api/mini-app/admin/users/detail", h.withSession(h.handleAdminUserDetail))
	mux.HandleFunc("/api/mini-app/admin/users/open", h.withSession(h.handleAdminUserDetail))
	mux.HandleFunc("/api/mini-app/admin/users/balance", h.withSession(h.handleAdminUserBalance))
	mux.HandleFunc("/api/mini-app/admin/users/subscription", h.withSession(h.handleAdminUserSubscription))
	mux.HandleFunc("/api/mini-app/admin/users/panel/settings", h.withSession(h.handlePanelUserSettings))
	mux.HandleFunc("/api/mini-app/admin/users/subscription/settings", h.withSession(h.handleAdminUserSettings))
	mux.HandleFunc("/api/mini-app/admin/users/subscription/select", h.withSession(h.handleAdminUserSelectSubscription))
	mux.HandleFunc("/api/mini-app/admin/users/subscription/delete", h.withSession(h.handleAdminUserDeleteSubscription))
	mux.HandleFunc("/api/mini-app/admin/users/subscription/reissue", h.withSession(h.handleAdminUserReissueSubscription))
	mux.HandleFunc("/api/mini-app/admin/users/block", h.withSession(h.handleAdminUserBlock))
	mux.HandleFunc("/api/mini-app/admin/users/message/state", h.withSession(h.handleAdminDirectMessageState))
	mux.HandleFunc("/api/mini-app/admin/users/message/capture", h.withSession(h.handleAdminDirectMessageCapture))
	mux.HandleFunc("/api/mini-app/admin/users/message/preview", h.withSession(h.handleAdminDirectMessagePreview))
	mux.HandleFunc("/api/mini-app/admin/users/message/send", h.withSession(h.handleAdminDirectMessageSend))
	mux.HandleFunc("/api/mini-app/admin/broadcast/state", h.withSession(h.handleAdminBroadcastState))
	mux.HandleFunc("/api/mini-app/admin/broadcast/templates", h.withSession(h.handleBroadcastTemplates))
	mux.HandleFunc("/api/mini-app/admin/broadcast/capture/start", h.withSession(h.handleAdminBroadcastCaptureStart))
	mux.HandleFunc("/api/mini-app/admin/broadcast/survey/capture/start", h.withSession(h.handleAdminSurveyCaptureStart))
	mux.HandleFunc("/api/mini-app/admin/broadcast/survey/capture/cancel", h.withSession(h.handleAdminSurveyCaptureCancel))
	mux.HandleFunc("/api/mini-app/admin/broadcast/buttons", h.withSession(h.handleAdminBroadcastButtons))
	mux.HandleFunc("/api/mini-app/admin/broadcast/expiration", h.withSession(h.handleAdminBroadcastExpiration))
	mux.HandleFunc("/api/mini-app/admin/broadcast/survey", h.withSession(h.handleAdminBroadcastSurvey))
	mux.HandleFunc("/api/mini-app/admin/broadcast/survey/results", h.withSession(h.handleAdminBroadcastSurveyResults))
	mux.HandleFunc("/api/mini-app/admin/broadcast/auto-reply", h.withSession(h.handleAdminBroadcastAutoReply))
	mux.HandleFunc("/api/mini-app/admin/broadcast/preview", h.withSession(h.handleAdminBroadcastPreview))
	mux.HandleFunc("/api/mini-app/admin/broadcast/send", h.withSession(h.handleAdminBroadcastSend))
	mux.HandleFunc("/api/mini-app/admin/broadcast/reset", h.withSession(h.handleAdminBroadcastReset))
	mux.HandleFunc("/api/mini-app/admin/broadcast/email/state", h.withSession(h.handleAdminEmailBroadcastState))
	mux.HandleFunc("/api/mini-app/admin/broadcast/email/save", h.withSession(h.handleAdminEmailBroadcastSave))
	mux.HandleFunc("/api/mini-app/admin/broadcast/email/preview", h.withSession(h.handleAdminEmailBroadcastPreview))
	mux.HandleFunc("/api/mini-app/admin/broadcast/email/send", h.withSession(h.handleAdminEmailBroadcastSend))
	mux.HandleFunc("/api/mini-app/support/refresh", h.withSession(h.handleSupportRefresh))
	mux.HandleFunc("/api/mini-app/support/create", h.withSession(h.handleSupportCreate))
	mux.HandleFunc("/api/mini-app/support/thread", h.withSession(h.handleSupportThread))
	mux.HandleFunc("/api/mini-app/support/send", h.withSession(h.handleSupportSend))
	mux.HandleFunc("/api/mini-app/support/send-media", h.withSession(h.handleSupportMediaUpload, "multipart/form-data"))
	mux.HandleFunc("/api/mini-app/support/media-link", h.withSession(h.handleSupportMediaLink))
	mux.HandleFunc("/api/mini-app/support/operator", h.withSession(h.handleSupportOperator))
	mux.HandleFunc("/api/mini-app/support/handoff", h.withSession(h.handleSupportHandoff))
	mux.HandleFunc("/api/mini-app/support/close", h.withSession(h.handleSupportClose))
	mux.HandleFunc("/api/payments/webhook/", h.handlePaymentIntegrationWebhook)
}

func (h *Handler) handlePublicConfig(w http.ResponseWriter, r *http.Request) {
	setAPIHeaders(w)
	if r.Method != http.MethodGet {
		h.writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "Method not allowed")
		return
	}

	settings := runtimeconfig.DefaultSettings()
	if h.runtimeSettings != nil {
		settings = h.runtimeSettings.Snapshot()
	}
	settings.HiddenServerNodes = nil
	settings.Torrents = runtimeconfig.TorrentSettings{}
	settings.Interactive = runtimeconfig.InteractiveSettings{}
	h.writeJSON(w, http.StatusOK, map[string]any{"ok": true, "data": settings})
}

func (h *Handler) serveRoot(w http.ResponseWriter, r *http.Request) {
	if h.serveAppRoute(w, r) {
		return
	}
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	if h.isAdminHost(r) {
		h.serveIndex(w, r)
		return
	}
	h.serveLanding(w, r)
}

func (h *Handler) serveIndex(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if h.adminBaseURL != "" && !h.isAdminHost(r) && r.URL.Query().Get("page") == "admin" {
		h.redirectToAdmin(w, r)
		return
	}
	data, err := fs.ReadFile(h.staticFS, "index.html")
	if err != nil {
		http.Error(w, "mini app is unavailable", http.StatusInternalServerError)
		return
	}

	setHTMLSecurityHeaders(w)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	settings := runtimeconfig.DefaultSettings()
	if h.runtimeSettings != nil {
		settings = h.runtimeSettings.Snapshot()
	}
	page := settings.Content.WebPage
	manifest := h.pwaManifestForRequest(settings, r)
	manifestData, _ := json.Marshal(manifest)
	manifestHash := sha256.Sum256(manifestData)
	manifestVersion := fmt.Sprintf("%x", manifestHash[:8])
	faviconURL := page.FaviconURL
	if faviconURL == "/mini-app/assets/brand-mark.png" {
		faviconURL += "?v=" + h.assetVersion
	}
	data = bytes.ReplaceAll(data, []byte("__TELEGRAM_BOT_ID__"), []byte(html.EscapeString(telegramBotID())))
	data = bytes.ReplaceAll(data, []byte("__GOOGLE_CLIENT_ID__"), []byte(html.EscapeString(config.GoogleClientID())))
	data = bytes.ReplaceAll(data, []byte("__GA4_MEASUREMENT_ID__"), []byte(ga4MeasurementID()))
	data = bytes.ReplaceAll(data, []byte("__YANDEX_METRIKA_COUNTER_ID__"), []byte(yandexCounterID()))
	data = bytes.ReplaceAll(data, []byte("__PUBLIC_BASE_URL__"), []byte(html.EscapeString(h.publicBaseURL)))
	data = bytes.ReplaceAll(data, []byte("__ADMIN_BASE_URL__"), []byte(html.EscapeString(h.adminBaseURL)))
	data = bytes.ReplaceAll(data, []byte("__CABINET_BASE_URL__"), []byte(html.EscapeString(h.cabinetBaseURL)))
	adminEntry := "off"
	if h.isAdminHost(r) || r.URL.Path == "/admin" || strings.HasPrefix(r.URL.Path, "/admin/") {
		adminEntry = "on"
	}
	data = bytes.ReplaceAll(data, []byte("__ADMIN_ENTRY__"), []byte(adminEntry))
	data = bytes.ReplaceAll(data, []byte("__PAGE_TITLE__"), []byte(html.EscapeString(page.Title)))
	data = bytes.ReplaceAll(data, []byte("__PAGE_DESCRIPTION__"), []byte(html.EscapeString(page.Description)))
	data = bytes.ReplaceAll(data, []byte("__FAVICON_URL__"), []byte(html.EscapeString(faviconURL)))
	data = bytes.ReplaceAll(data, []byte("__PWA_NAME__"), []byte(html.EscapeString(manifest.Name)))
	data = bytes.ReplaceAll(data, []byte("__PWA_BRAND_VERSION__"), []byte(manifestVersion))
	data = bytes.ReplaceAll(data, []byte("__ASSET_VERSION__"), []byte(h.assetVersion))
	if r.Method == http.MethodHead {
		return
	}
	_, _ = w.Write(data)
}

func (h *Handler) serveManifest(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	settings := runtimeconfig.DefaultSettings()
	if h.runtimeSettings != nil {
		settings = h.runtimeSettings.Snapshot()
	}
	payload, err := json.Marshal(h.pwaManifestForRequest(settings, r))
	if err != nil {
		http.Error(w, "manifest is unavailable", http.StatusInternalServerError)
		return
	}

	setCommonSecurityHeaders(w)
	w.Header().Set("Content-Type", "application/manifest+json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	if r.Method == http.MethodHead {
		return
	}
	_, _ = w.Write(payload)
}

func (h *Handler) pwaManifestForRequest(settings runtimeconfig.Settings, r *http.Request) pwaManifest {
	manifest := buildPWAManifest(settings, h.assetVersion)
	manifest.StartURL = "/cabinet/dashboard"
	manifest.Scope = "/"
	if h.isCabinetHost(r) {
		manifest.StartURL = "/dashboard"
	}
	if h.isAdminHost(r) {
		manifest.Name += " Admin"
		manifest.ShortName = truncatePWAName(manifest.Name, 30)
		manifest.ID = "/"
		manifest.StartURL = "/"
		manifest.Scope = "/"
		manifest.BackgroundColor = "#0d1117"
		manifest.ThemeColor = "#0d1117"
		manifest.Orientation = "any"
	}
	return manifest
}

func buildPWAManifest(settings runtimeconfig.Settings, assetVersion string) pwaManifest {
	defaults := runtimeconfig.DefaultSettings()
	name := fallbackText(settings.Content.BrandName, fallbackText(settings.Content.WebPage.Title, defaults.Content.BrandName))
	description := fallbackText(settings.Content.WebPage.Description, name+" Mini App")
	background := fallbackText(settings.Appearance.Colors["background"], "#000000")
	logoURL := strings.TrimSpace(settings.Content.LogoURL)
	icons := []pwaManifestIcon{
		{Source: versionedPWAAsset("/mini-app/assets/pwa-192.png", assetVersion), Sizes: "192x192", Type: "image/png", Purpose: "any maskable"},
		{Source: versionedPWAAsset("/mini-app/assets/pwa-512.png", assetVersion), Sizes: "512x512", Type: "image/png", Purpose: "any maskable"},
	}
	if logoURL != "" && logoURL != defaults.Content.LogoURL {
		iconType := pwaIconContentType(logoURL)
		icons = []pwaManifestIcon{
			{Source: logoURL, Sizes: "192x192", Type: iconType, Purpose: "any"},
			{Source: logoURL, Sizes: "512x512", Type: iconType, Purpose: "any"},
		}
	}
	return pwaManifest{
		Name:            name,
		ShortName:       truncatePWAName(name, 30),
		Description:     description,
		ID:              "/mini-app/",
		StartURL:        "/mini-app/",
		Scope:           "/mini-app/",
		Display:         "standalone",
		BackgroundColor: background,
		ThemeColor:      background,
		Orientation:     "portrait",
		Icons:           icons,
	}
}

func versionedPWAAsset(assetURL, assetVersion string) string {
	if strings.TrimSpace(assetVersion) == "" {
		return assetURL
	}
	return assetURL + "?v=" + url.QueryEscape(assetVersion)
}

func pwaIconContentType(iconURL string) string {
	parsed, err := url.Parse(iconURL)
	if err != nil {
		return ""
	}
	switch strings.ToLower(path.Ext(parsed.Path)) {
	case ".png":
		return "image/png"
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".webp":
		return "image/webp"
	default:
		return ""
	}
}

func truncatePWAName(value string, limit int) string {
	runes := []rune(strings.TrimSpace(value))
	if limit <= 0 || len(runes) <= limit {
		return string(runes)
	}
	return string(runes[:limit])
}

func (h *Handler) serveAppOpener(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	data, err := fs.ReadFile(h.staticFS, "open-app.html")
	if err != nil {
		http.Error(w, "app opener is unavailable", http.StatusInternalServerError)
		return
	}

	setHTMLSecurityHeaders(w)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	data = bytes.ReplaceAll(data, []byte("__ASSET_VERSION__"), []byte(h.assetVersion))
	if r.Method == http.MethodHead {
		return
	}
	_, _ = w.Write(data)
}

func staticAssetVersion(staticFS fs.FS) (string, error) {
	hasher := sha256.New()
	err := fs.WalkDir(staticFS, ".", func(filePath string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() {
			return nil
		}

		file, err := staticFS.Open(filePath)
		if err != nil {
			return err
		}
		defer file.Close()

		_, _ = io.WriteString(hasher, filePath)
		if _, err := io.Copy(hasher, file); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		return "", fmt.Errorf("hash mini app assets: %w", err)
	}

	return fmt.Sprintf("%x", hasher.Sum(nil)[:8]), nil
}

func (h *Handler) withSession(next func(http.ResponseWriter, *http.Request, *session, *database.Customer), acceptedContentTypes ...string) http.HandlerFunc {
	if len(acceptedContentTypes) == 0 {
		acceptedContentTypes = []string{"application/json"}
	}
	contentTypeError := "JSON required"
	if len(acceptedContentTypes) == 1 && strings.EqualFold(acceptedContentTypes[0], "multipart/form-data") {
		contentTypeError = "Multipart form data required"
	}

	return func(w http.ResponseWriter, r *http.Request) {
		setAPIHeaders(w)
		if h.adminBaseURL != "" && !h.isAdminHost(r) && strings.HasPrefix(r.URL.Path, "/api/mini-app/admin/") {
			h.writeError(w, http.StatusForbidden, "admin_host_required", "Откройте отдельную панель администратора")
			return
		}
		realtimeRequest := r.URL.Path == "/api/mini-app/realtime"

		if r.Method != http.MethodPost {
			h.writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "Method not allowed")
			return
		}
		if contentType := strings.TrimSpace(r.Header.Get("Content-Type")); contentType != "" && !hasAcceptedContentType(contentType, acceptedContentTypes) {
			h.writeError(w, http.StatusUnsupportedMediaType, "unsupported_media_type", contentTypeError)
			return
		}

		initData, loginData, telegramToken, googleToken, err := extractAuthData(r)
		if err != nil {
			slog.Warn("mini app: failed to extract auth data", "error", err)
			h.writeError(w, http.StatusBadRequest, "invalid_request", "Некорректный запрос")
			return
		}

		var sess *session
		var customer *database.Customer
		if strings.TrimSpace(googleToken) != "" && strings.TrimSpace(initData) == "" && strings.TrimSpace(loginData) == "" && strings.TrimSpace(telegramToken) == "" {
			if h.runtimeSettings != nil && !h.runtimeSettings.FeatureEnabled("google") {
				h.writeError(w, http.StatusServiceUnavailable, "feature_disabled", "Google login is temporarily unavailable")
				return
			}
			var created bool
			sess, customer, created, err = h.sessionFromGoogleLogin(r.Context(), googleToken)
			if err == nil && created {
				h.notifyGoogleRegistration(customer, r)
			}
			if err == nil && sess != nil {
				if customer != nil && customer.TelegramUsername != nil {
					sess.User.Username = strings.TrimSpace(*customer.TelegramUsername)
				}
				if sessionData, sessionErr := createBrowserSessionData(sess, config.TelegramToken(), currentMiniAppTime()); sessionErr == nil {
					w.Header().Set("X-Telegram-Session-Data", sessionData)
				} else {
					slog.Warn("mini app: failed to create persistent Google browser session", "error", sessionErr)
				}
			}
		} else {
			if strings.TrimSpace(initData) != "" {
				sess, err = parseAndValidateInitData(initData, config.TelegramToken())
			} else if strings.TrimSpace(telegramToken) != "" {
				var identity *telegramOIDCIdentity
				identity, err = validateTelegramIDToken(r.Context(), telegramToken, telegramBotID())
				if err == nil {
					sess = &session{
						AuthDate: identity.IssuedAt,
						Provider: sessionProviderTelegram,
						User: telegramUser{
							ID:        identity.ID,
							FirstName: identity.FirstName,
							LastName:  identity.LastName,
							Username:  identity.Username,
							PhotoURL:  identity.Picture,
						},
					}
					if sessionData, sessionErr := createTelegramBrowserSessionData(sess.User, config.TelegramToken(), currentMiniAppTime()); sessionErr == nil {
						w.Header().Set("X-Telegram-Session-Data", sessionData)
					}
				}
			} else {
				sess, err = parseAndValidateLoginData(loginData, config.TelegramToken())
				if err == nil {
					if sessionData, sessionErr := createBrowserSessionData(sess, config.TelegramToken(), currentMiniAppTime()); sessionErr == nil {
						w.Header().Set("X-Telegram-Session-Data", sessionData)
					} else {
						slog.Warn("mini app: failed to refresh browser session", "error", sessionErr)
					}
				}
			}
		}
		if err != nil {
			slog.Warn("mini app: auth validation failed", "error", err, "path", r.URL.Path)
			if errors.Is(err, errGoogleAuthNotConfigured) {
				h.writeError(w, http.StatusServiceUnavailable, "google_not_configured", "Google login is not configured")
				return
			}
			if errors.Is(err, errGoogleAlreadyLinked) {
				h.writeError(w, http.StatusConflict, "google_already_linked", "This Google account is already linked")
				return
			}
			if errors.Is(err, errGoogleCustomerSync) {
				h.writeError(w, http.StatusInternalServerError, "google_login_failed", "Could not create the Google profile")
				return
			}
			h.writeError(w, http.StatusUnauthorized, "unauthorized", "Authorize with Telegram")
			return
		}
		if err := h.resolveAdminAccess(r.Context(), sess); err != nil {
			slog.Error("mini app: resolve administrator access", "error", err)
			h.writeError(w, http.StatusServiceUnavailable, "access_unavailable", "Не удалось проверить доступ")
			return
		}
		if !adminRouteAllowed(sess.access(), r.URL.Path) {
			h.writeError(w, http.StatusForbidden, "forbidden", "Недостаточно прав")
			return
		}
		if h.isAdminHost(r) && !sess.isAdministrator() {
			h.writeError(w, http.StatusForbidden, "forbidden", "Доступ к панели разрешён только администраторам")
			return
		}
		r = r.WithContext(context.WithValue(r.Context(), adminAccessContextKey{}, sess.access()))
		if sess.Provider == sessionProviderEmail {
			customer, err = h.customerRepository.FindByEmailIdentity(r.Context(), sess.User.ID, sess.Email)
			if err != nil || customer == nil || customer.TelegramID != sess.User.ID {
				h.writeError(w, http.StatusUnauthorized, "unauthorized", "Email session expired")
				return
			}
		}

		if config.GetBlockedTelegramIds()[sess.User.ID] {
			h.writeErrorWithMeta(w, http.StatusForbidden, "user_blocked", "Доступ заблокирован", map[string]string{"reason": ""})
			return
		}
		if h.runtimeSettings != nil {
			maintenance := runtimeconfig.LocalizeMaintenanceDefaults(h.runtimeSettings.Maintenance(), h.runtimeSettings.Language())
			if maintenance.Enabled && !sess.isAdministrator() && !realtimeRequest {
				h.writeErrorWithMeta(w, http.StatusServiceUnavailable, "maintenance", "Service is under maintenance", maintenance)
				return
			}
			if !h.runtimeSettings.FeatureEnabled("mini_app") && !sess.isAdministrator() && !realtimeRequest {
				h.writeError(w, http.StatusServiceUnavailable, "feature_disabled", "Mini app is temporarily unavailable")
				return
			}
			if feature := runtimeFeatureForPath(r.URL.Path); feature != "" && !h.runtimeSettings.FeatureEnabled(feature) {
				h.writeError(w, http.StatusServiceUnavailable, "feature_disabled", "This function is temporarily unavailable")
				return
			}
		}
		if !h.rateLimiter.Allow(rateLimitKey(r.URL.Path, sess.User.ID), miniAppRateLimitRule(r.URL.Path), time.Now().UTC()) {
			w.Header().Set("Retry-After", "60")
			h.writeError(w, http.StatusTooManyRequests, "too_many_requests", "Слишком много запросов, попробуйте чуть позже")
			return
		}

		if customer == nil {
			customer, err = h.ensureCustomer(r.Context(), sess)
			if err != nil {
				slog.Error("mini app: ensure customer", "error", err)
				h.writeError(w, http.StatusInternalServerError, "customer_sync_failed", "Не удалось обновить профиль")
				return
			}
		}
		if customer.IsBlocked && !sess.access().IsOwner && !realtimeRequest {
			reason := ""
			if customer.BlockedReason != nil && strings.TrimSpace(*customer.BlockedReason) != "" {
				reason = strings.TrimSpace(*customer.BlockedReason)
			}
			h.writeErrorWithMeta(w, http.StatusForbidden, "user_blocked", "Доступ заблокирован", map[string]string{"reason": reason})
			return
		}
		forceChannelCheck := strings.TrimSpace(r.Header.Get("X-Force-Channel-Check")) == "1"
		verified := true
		if !realtimeRequest {
			verified, err = h.verifyRequiredChannelSubscription(r.Context(), customer, forceChannelCheck)
		}
		if err != nil {
			slog.Error("mini app: required channel verification failed", "error", err, "telegramId", utils.MaskHalfInt64(sess.User.ID))
			h.writeErrorWithMeta(w, http.StatusForbidden, "channel_subscription_check_failed", "Не удалось проверить подписку", h.requiredChannelSubscriptionMeta())
			return
		}
		if !verified {
			h.writeErrorWithMeta(w, http.StatusForbidden, "channel_subscription_required", "Подпишитесь на канал, чтобы продолжить", h.requiredChannelSubscriptionMeta())
			return
		}

		h.runAdminActivity(w, r, sess, customer, func(w http.ResponseWriter, r *http.Request, sess *session, customer *database.Customer) {
			h.runUserActivity(w, r, sess, customer, next)
		})
	}
}

func hasAcceptedContentType(contentType string, acceptedContentTypes []string) bool {
	normalized := strings.ToLower(strings.TrimSpace(contentType))
	for _, accepted := range acceptedContentTypes {
		if strings.HasPrefix(normalized, strings.ToLower(strings.TrimSpace(accepted))) {
			return true
		}
	}
	return false
}

func extractAuthData(r *http.Request) (string, string, string, string, error) {
	if headerValue := strings.TrimSpace(r.Header.Get("X-Telegram-Init-Data")); headerValue != "" {
		return headerValue, "", "", "", nil
	}
	if headerValue := strings.TrimSpace(r.Header.Get("X-Telegram-ID-Token")); headerValue != "" {
		return "", "", headerValue, "", nil
	}
	if headerValue := strings.TrimSpace(r.Header.Get("X-Telegram-Login-Data")); headerValue != "" {
		return "", headerValue, "", "", nil
	}
	if headerValue := strings.TrimSpace(r.Header.Get("X-Google-ID-Token")); headerValue != "" {
		return "", "", "", headerValue, nil
	}

	if r.Body == nil {
		return "", "", "", "", nil
	}

	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		return "", "", "", "", err
	}
	r.Body = io.NopCloser(bytes.NewReader(body))

	if len(bytes.TrimSpace(body)) == 0 {
		return "", "", "", "", nil
	}

	var payload authRequest
	if err := json.Unmarshal(body, &payload); err != nil {
		return "", "", "", "", err
	}

	return strings.TrimSpace(payload.InitData), strings.TrimSpace(payload.LoginData), strings.TrimSpace(payload.TelegramIDToken), strings.TrimSpace(payload.GoogleIDToken), nil
}

func (h *Handler) sessionFromGoogleLogin(ctx context.Context, idToken string) (*session, *database.Customer, bool, error) {
	identity, err := validateGoogleIDToken(ctx, idToken, config.GoogleClientID())
	if err != nil {
		return nil, nil, false, err
	}

	customer, created, err := h.customerRepository.FindOrCreateByGoogleIdentityWithCreated(ctx, identity.Subject, identity.Email, identity.EmailVerified, h.language())
	if err != nil {
		if errors.Is(err, database.ErrGoogleIdentityConflict) {
			return nil, nil, false, errGoogleAlreadyLinked
		}
		return nil, nil, false, fmt.Errorf("%w: %v", errGoogleCustomerSync, err)
	}

	return &session{
		AuthDate: time.Now().UTC(),
		Provider: sessionProviderGoogle,
		User: telegramUser{
			ID:           customer.TelegramID,
			FirstName:    identity.Name,
			PhotoURL:     identity.Picture,
			LanguageCode: h.language(),
		},
		GoogleSubject:       identity.Subject,
		GoogleEmail:         identity.Email,
		GoogleEmailVerified: identity.EmailVerified,
	}, customer, created, nil
}

func telegramBotUsername() string {
	botURL := strings.TrimSpace(config.BotURL())
	if botURL == "" {
		return ""
	}

	parsed, err := url.Parse(botURL)
	if err == nil && parsed.Host != "" {
		return strings.Trim(strings.TrimPrefix(parsed.Path, "/"), " /")
	}

	return strings.Trim(strings.TrimPrefix(strings.TrimPrefix(botURL, "https://t.me/"), "http://t.me/"), " /")
}

func telegramBotID() string {
	token := strings.TrimSpace(config.TelegramToken())
	index := strings.Index(token, ":")
	if index <= 0 {
		return ""
	}

	return strings.TrimSpace(token[:index])
}

func (h *Handler) handleBootstrap(w http.ResponseWriter, r *http.Request, sess *session, customer *database.Customer) {
	started := time.Now()
	fast := strings.EqualFold(strings.TrimSpace(r.Header.Get("X-Bootstrap-Mode")), "fast")
	payload, err := h.buildBootstrapResponseMode(r.Context(), sess, customer, fast)
	if err != nil {
		if errors.Is(err, errSubscriptionObservationChanged) {
			h.writeError(w, http.StatusConflict, "subscription_state_changed", "Подписка обновилась. Повторите запрос")
			return
		}
		slog.Error("mini app: bootstrap", "error", err, "telegramId", utils.MaskHalfInt64(sess.User.ID), "duration", time.Since(started))
		h.writeError(w, http.StatusInternalServerError, "bootstrap_failed", "Не удалось загрузить данные")
		return
	}

	slog.Info("mini app: bootstrap success", "telegramId", utils.MaskHalfInt64(sess.User.ID), "duration", time.Since(started))
	h.writeJSON(w, http.StatusOK, map[string]any{
		"ok":   true,
		"data": payload,
	})
}

func (h *Handler) handleSelectSubscription(w http.ResponseWriter, r *http.Request, sess *session, customer *database.Customer) {
	if r.Method != http.MethodPost {
		h.writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "Method not allowed")
		return
	}
	var req subscriptionSelectRequest
	if err := h.decodeJSONRequest(w, r, 2048, &req); err != nil || req.ID <= 0 {
		h.writeError(w, http.StatusBadRequest, "invalid_subscription", "Не удалось выбрать подписку")
		return
	}
	if h.subscriptionRepository == nil {
		h.writeError(w, http.StatusServiceUnavailable, "subscriptions_unavailable", "Подписки временно недоступны")
		return
	}
	if err := h.subscriptionRepository.SetActive(r.Context(), customer.ID, req.ID); err != nil {
		status := http.StatusInternalServerError
		if errors.Is(err, database.ErrCustomerSubscriptionNotFound) {
			status = http.StatusNotFound
		}
		h.writeError(w, status, "subscription_select_failed", "Не удалось выбрать подписку")
		return
	}
	h.writeSubscriptionBootstrap(w, r, sess, customer, "Подписка выбрана")
}

func (h *Handler) handleCreateSubscription(w http.ResponseWriter, r *http.Request, sess *session, customer *database.Customer) {
	if r.Method != http.MethodPost {
		h.writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "Method not allowed")
		return
	}
	var req subscriptionNameRequest
	if err := h.decodeJSONRequest(w, r, 4096, &req); err != nil {
		h.writeError(w, http.StatusBadRequest, "invalid_request", "Некорректный запрос")
		return
	}
	if h.subscriptionRepository == nil {
		h.writeError(w, http.StatusServiceUnavailable, "subscriptions_unavailable", "Подписки временно недоступны")
		return
	}
	if _, err := h.subscriptionRepository.EnsurePrimary(r.Context(), customer); err != nil {
		h.writeError(w, http.StatusInternalServerError, "subscription_create_failed", "Не удалось создать подписку")
		return
	}
	if _, err := h.subscriptionRepository.CreateAdditional(r.Context(), customer.ID, req.Name); err != nil {
		switch {
		case errors.Is(err, database.ErrSubscriptionLimitReached):
			h.writeError(w, http.StatusConflict, "subscription_limit", "Можно создать не больше трёх подписок")
		case strings.Contains(err.Error(), "name"):
			h.writeError(w, http.StatusBadRequest, "subscription_name_invalid", "Введите название до 40 символов")
		default:
			h.writeError(w, http.StatusInternalServerError, "subscription_create_failed", "Не удалось создать подписку")
		}
		return
	}
	h.writeSubscriptionBootstrap(w, r, sess, customer, "Подписка создана")
}

func (h *Handler) handleRenameSubscription(w http.ResponseWriter, r *http.Request, sess *session, customer *database.Customer) {
	if r.Method != http.MethodPost {
		h.writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "Method not allowed")
		return
	}
	var req subscriptionNameRequest
	if err := h.decodeJSONRequest(w, r, 4096, &req); err != nil || req.ID <= 0 {
		h.writeError(w, http.StatusBadRequest, "invalid_request", "Некорректный запрос")
		return
	}
	if h.subscriptionRepository == nil {
		h.writeError(w, http.StatusServiceUnavailable, "subscriptions_unavailable", "Подписки временно недоступны")
		return
	}
	if err := h.subscriptionRepository.Rename(r.Context(), customer.ID, req.ID, req.Name); err != nil {
		switch {
		case errors.Is(err, database.ErrCustomerSubscriptionNotFound):
			h.writeError(w, http.StatusNotFound, "subscription_not_found", "Подписка не найдена")
		case strings.Contains(err.Error(), "name"):
			h.writeError(w, http.StatusBadRequest, "subscription_name_invalid", "Введите название до 40 символов")
		default:
			h.writeError(w, http.StatusInternalServerError, "subscription_rename_failed", "Не удалось переименовать подписку")
		}
		return
	}
	h.writeSubscriptionBootstrap(w, r, sess, customer, "Название сохранено")
}

func (h *Handler) handleDeleteSubscription(w http.ResponseWriter, r *http.Request, sess *session, customer *database.Customer) {
	if r.Method != http.MethodPost {
		h.writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "Method not allowed")
		return
	}
	var req subscriptionDeleteRequest
	if err := h.decodeJSONRequest(w, r, 2048, &req); err != nil || req.ID <= 0 {
		h.writeError(w, http.StatusBadRequest, "invalid_request", "Некорректный запрос")
		return
	}
	if h.subscriptionRepository == nil {
		h.writeError(w, http.StatusServiceUnavailable, "subscriptions_unavailable", "Подписки временно недоступны")
		return
	}
	subscription, err := h.subscriptionRepository.FindForCustomer(r.Context(), customer.ID, req.ID)
	if err != nil || subscription == nil {
		h.writeError(w, http.StatusNotFound, "subscription_not_found", "Подписка не найдена")
		return
	}
	if subscription.IsPrimary {
		h.writeError(w, http.StatusBadRequest, "primary_subscription", "Основную подписку удалить нельзя")
		return
	}
	hasPendingPurchase, err := h.purchaseRepository.HasPendingPurchaseBySubscription(r.Context(), customer.ID, subscription.ID)
	if err != nil {
		h.writeError(w, http.StatusInternalServerError, "subscription_delete_failed", "Не удалось проверить платежи подписки")
		return
	}
	if hasPendingPurchase {
		h.writeError(w, http.StatusConflict, "subscription_purchase_pending", "Сначала завершите или отмените оплату этой подписки")
		return
	}
	userID, userUUID := customerSubscriptionIdentity(subscription)
	if userID > 0 || userUUID != uuid.Nil {
		if h.remnawaveClient == nil {
			h.writeError(w, http.StatusServiceUnavailable, "subscription_delete_failed", "Панель временно недоступна")
			return
		}
		if err := h.remnawaveClient.DeleteUser(r.Context(), userID, userUUID); err != nil {
			slog.Error("mini app: delete panel subscription", "error", err, "subscriptionId", subscription.ID, "customerId", utils.MaskHalfInt64(customer.ID))
			h.writeError(w, http.StatusBadGateway, "subscription_delete_failed", "Не удалось удалить подписку из панели")
			return
		}
	}
	if err := h.subscriptionRepository.DeleteAdditional(r.Context(), customer.ID, subscription.ID); err != nil {
		h.writeError(w, http.StatusInternalServerError, "subscription_delete_failed", "Не удалось удалить подписку")
		return
	}
	primary, err := h.subscriptionRepository.EnsurePrimary(r.Context(), customer)
	if err != nil || primary == nil || h.subscriptionRepository.SetActive(r.Context(), customer.ID, primary.ID) != nil {
		h.writeError(w, http.StatusInternalServerError, "subscription_select_failed", "Подписка удалена, но не удалось выбрать основную")
		return
	}
	h.writeSubscriptionBootstrap(w, r, sess, customer, "Подписка удалена")
}

func (h *Handler) writeSubscriptionBootstrap(w http.ResponseWriter, r *http.Request, sess *session, customer *database.Customer, message string) {
	payload, err := h.buildBootstrapResponse(r.Context(), sess, customer)
	if err != nil {
		h.writeError(w, http.StatusInternalServerError, "bootstrap_failed", "Не удалось обновить интерфейс")
		return
	}
	h.writeJSON(w, http.StatusOK, map[string]any{"ok": true, "message": message, "data": payload})
}

func (h *Handler) handleLinkGoogle(w http.ResponseWriter, r *http.Request, sess *session, customer *database.Customer) {
	if h.runtimeSettings != nil && !h.runtimeSettings.FeatureEnabled("google") {
		h.writeError(w, http.StatusServiceUnavailable, "feature_disabled", "Gmail login is temporarily unavailable")
		return
	}
	var req googleLinkRequest
	if err := h.decodeJSONRequest(w, r, 1<<20, &req); err != nil {
		h.writeError(w, http.StatusBadRequest, "invalid_request", "Invalid request")
		return
	}

	identity, err := validateGoogleIDToken(r.Context(), req.GoogleIDToken, config.GoogleClientID())
	if err != nil {
		slog.Warn("mini app: google link validation failed", "error", err, "telegramId", utils.MaskHalfInt64(sess.User.ID))
		if errors.Is(err, errGoogleAuthNotConfigured) {
			h.writeError(w, http.StatusServiceUnavailable, "google_not_configured", "Gmail login is not configured")
			return
		}
		h.writeError(w, http.StatusUnauthorized, "google_invalid", "Gmail authorization failed")
		return
	}

	customer, err = h.linkGoogleIdentity(r.Context(), customer, identity)
	if err != nil {
		slog.Error("mini app: google link failed", "error", err, "telegramId", utils.MaskHalfInt64(sess.User.ID))
		if errors.Is(err, errGoogleAlreadyLinked) {
			h.writeError(w, http.StatusConflict, "google_already_linked", "This Gmail is already linked")
			return
		}
		h.writeError(w, http.StatusInternalServerError, "google_link_failed", "Could not link Gmail")
		return
	}

	payload, err := h.buildBootstrapResponse(r.Context(), sess, customer)
	if err != nil {
		slog.Error("mini app: google link bootstrap failed", "error", err, "telegramId", utils.MaskHalfInt64(sess.User.ID))
		h.writeError(w, http.StatusInternalServerError, "bootstrap_failed", "Could not load data")
		return
	}

	h.writeJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"message": "Gmail linked",
		"data":    payload,
	})
}

func (h *Handler) linkGoogleIdentity(ctx context.Context, customer *database.Customer, identity *googleIdentity) (*database.Customer, error) {
	if customer == nil || identity == nil {
		return nil, fmt.Errorf("invalid google link context")
	}

	existingBySubject, err := h.customerRepository.FindByGoogleSubject(ctx, identity.Subject)
	if err != nil {
		return nil, fmt.Errorf("google subject lookup failed: %w", err)
	}
	if existingBySubject != nil && existingBySubject.ID != customer.ID {
		return nil, errGoogleAlreadyLinked
	}

	existingByEmail, err := h.customerRepository.FindByGoogleEmail(ctx, identity.Email)
	if err != nil {
		return nil, fmt.Errorf("google email lookup failed: %w", err)
	}
	if existingByEmail != nil && existingByEmail.ID != customer.ID {
		return nil, errGoogleAlreadyLinked
	}

	customer, err = h.customerRepository.LinkGoogleIdentity(ctx, customer.ID, identity.Subject, identity.Email, identity.EmailVerified)
	if err != nil {
		if strings.Contains(err.Error(), "idx_customer_google") {
			return nil, errGoogleAlreadyLinked
		}
		return nil, err
	}

	return customer, nil
}

func (h *Handler) handleActivateTrial(w http.ResponseWriter, r *http.Request, sess *session, customer *database.Customer) {
	if h.runtimeSettings != nil && !h.runtimeSettings.FeatureEnabled("trials") {
		h.writeError(w, http.StatusServiceUnavailable, "feature_disabled", "Trial activation is temporarily unavailable")
		return
	}
	if customer.TelegramIDIsSynthetic {
		email, err := h.customerRepository.EmailForCustomer(r.Context(), customer.ID)
		if err != nil {
			h.writeError(w, http.StatusInternalServerError, "trial_failed", "Не удалось проверить привязку Telegram")
			return
		}
		if emailTrialNeedsTelegram(customer, email) {
			h.writeError(w, http.StatusForbidden, "trial_telegram_required", "Привяжите Telegram, чтобы получить пробный период")
			return
		}
	}
	activeSubscription, _, err := h.loadCustomerSubscriptions(r.Context(), customer)
	if err != nil {
		h.writeError(w, http.StatusInternalServerError, "trial_failed", "Не удалось проверить подписку")
		return
	}
	if activeSubscription == nil || !activeSubscription.IsPrimary {
		h.writeError(w, http.StatusBadRequest, "trial_primary_only", "Пробный период доступен только для основной подписки")
		return
	}
	customer = h.syncCustomerState(r.Context(), customer)
	trialEligible, err := h.canActivateTrial(r.Context(), customer)
	if err != nil {
		slog.Error("mini app: trial eligibility check failed", "error", err)
		h.writeError(w, http.StatusInternalServerError, "trial_failed", "Не удалось проверить пробный период")
		return
	}
	if !trialEligible {
		h.writeError(w, http.StatusBadRequest, "trial_unavailable", "Пробный период недоступен")
		return
	}

	browserDeviceHash, err := trialBrowserDeviceHash(r)
	if err != nil {
		h.writeError(w, http.StatusBadRequest, "trial_device_required", "Не удалось подтвердить устройство")
		return
	}
	if customer.TelegramIDIsSynthetic && browserDeviceHash == "" {
		h.writeError(w, http.StatusBadRequest, "trial_device_required", "Для пробного периода требуется подтверждение устройства")
		return
	}
	if err = h.customerRepository.ReserveTrialActivation(r.Context(), customer.ID, sess.GoogleSubject, browserDeviceHash); err != nil {
		if errors.Is(err, database.ErrTrialIdentityAlreadyClaimed) {
			h.writeError(w, http.StatusConflict, "trial_identity_used", "Пробный период уже использован этим аккаунтом или устройством")
			return
		}
		slog.Error("mini app: reserve trial activation", "error", err, "customerId", utils.MaskHalfInt64(customer.ID))
		h.writeError(w, http.StatusInternalServerError, "trial_failed", "Не удалось проверить пробный период")
		return
	}
	trialGranted := false
	defer func() {
		if trialGranted {
			return
		}
		releaseCtx, releaseCancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer releaseCancel()
		if releaseErr := h.customerRepository.ReleaseTrialActivation(releaseCtx, customer.ID); releaseErr != nil {
			slog.Warn("mini app: release trial activation claim", "error", releaseErr, "customerId", utils.MaskHalfInt64(customer.ID))
		}
	}()

	ctxWithProfile := contextWithSessionTelegramProfile(r.Context(), sess)
	if _, err := h.paymentService.ActivateTrial(ctxWithProfile, sess.User.ID); err != nil {
		slog.Error("mini app: activate trial", "error", err)
		h.writeError(w, http.StatusInternalServerError, "trial_failed", "Не удалось активировать пробный период")
		return
	}
	trialGranted = true
	if err := h.customerRepository.MarkTrialActivationGranted(r.Context(), customer.ID); err != nil {
		slog.Warn("mini app: mark trial activation claim", "error", err, "customerId", utils.MaskHalfInt64(customer.ID))
	}

	updatedCustomer, err := h.customerRepository.FindByTelegramId(r.Context(), sess.User.ID)
	if err != nil || updatedCustomer == nil {
		h.writeError(w, http.StatusInternalServerError, "trial_failed", "Не удалось обновить состояние подписки")
		return
	}

	payload, err := h.buildBootstrapResponse(r.Context(), sess, updatedCustomer)
	if err != nil {
		h.writeError(w, http.StatusInternalServerError, "trial_failed", "Не удалось обновить интерфейс")
		return
	}

	h.writeJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"message": "Пробный период активирован",
		"data":    payload,
	})
}

func emailTrialNeedsTelegram(customer *database.Customer, linkedEmail string) bool {
	return customer != nil && customer.TelegramIDIsSynthetic && linkedEmail != ""
}

func trialBrowserDeviceHash(r *http.Request) (string, error) {
	if r == nil {
		return "", nil
	}
	raw := strings.TrimSpace(r.Header.Get("X-Client-Device-Fingerprint"))
	if raw == "" {
		return "", nil
	}
	if !trialDeviceFingerprintPattern.MatchString(raw) {
		return "", fmt.Errorf("invalid browser device fingerprint")
	}
	digest := hmacSHA256([]byte(config.TelegramToken()), []byte("mini-app-trial-device\x00"+raw))
	return fmt.Sprintf("%x", digest), nil
}

func (h *Handler) handleCreatePurchase(w http.ResponseWriter, r *http.Request, sess *session, customer *database.Customer) {
	var req purchaseRequest
	if err := h.decodeJSONRequest(w, r, 4096, &req); err != nil {
		h.writeError(w, http.StatusBadRequest, "invalid_request", "Некорректный запрос")
		return
	}

	invoiceType, err := mapPaymentMethod(req.PaymentMethod)
	if err != nil {
		h.writeError(w, http.StatusBadRequest, "unsupported_payment_method", "Этот способ оплаты недоступен")
		return
	}
	allowedMethods, err := h.availablePaymentMethods(r.Context(), customer)
	if err != nil {
		slog.Error("mini app: resolve payment methods", "error", err)
		h.writeError(w, http.StatusInternalServerError, "payment_config_failed", "Не удалось определить способы оплаты")
		return
	}
	if !allowedMethods[req.PaymentMethod] {
		h.writeError(w, http.StatusBadRequest, "unsupported_payment_method", "Этот способ оплаты недоступен")
		return
	}
	p2pDestination := database.P2PDestinationSnapshot{}
	if invoiceType == database.InvoiceTypeP2P {
		p2pDestination, err = h.p2pDestinationForRequest(req.P2PDestinationID, req.P2PSenderReference)
		if err != nil {
			h.writeError(w, http.StatusBadRequest, "invalid_p2p_request", err.Error())
			return
		}
	}

	plan, ok := h.checkoutPlanForRequest(req.PlanID, req.Months)
	if !ok {
		h.writeError(w, http.StatusBadRequest, "unsupported_plan", "Этот тариф недоступен")
		return
	}
	price, ok := checkoutAmountForPlan(plan, invoiceType)
	if !ok {
		h.writeError(w, http.StatusBadRequest, "unsupported_plan", "Этот тариф недоступен")
		return
	}
	if req.PromoCode != "" {
		promo, _, promoErrCode, err := h.resolvePromoCode(r.Context(), customer.ID, req.PromoCode)
		if err != nil {
			h.writeError(w, http.StatusBadRequest, "unsupported_plan", "Оплата в Stars для этого тарифа отключена")
			return
		}
		if promoErrCode != "" || promo == nil || promo.RewardType != "discount" {
			h.writeError(w, http.StatusBadRequest, "promo_reward_requires_activation", promoErrorMessage("promo_reward_requires_activation"))
			return
		}
	}

	ctxWithProfile := contextWithSessionTelegramProfile(r.Context(), sess)
	paymentURL, purchaseID, err := h.paymentService.CreatePurchaseWithOptions(ctxWithProfile, float64(price), plan.Months, customer, invoiceType, payment.CreatePurchaseOptions{
		PaymentMethodID: req.PaymentMethod, PaymentChannel: req.PaymentChannel,
		DurationDays:       plan.Days,
		AgreementAccepted:  true,
		PlanID:             plan.ID,
		TrafficLimitBytes:  &plan.TrafficLimitBytes,
		DeviceLimitCount:   &plan.DeviceLimitCount,
		P2PSenderReference: strings.TrimSpace(req.P2PSenderReference),
		P2PDestination:     p2pDestination,
		ReturnTarget:       req.ReturnTarget,
		ReceiptEmail:       req.ReceiptEmail,
		ClientIP:           publicRequestIP(r),
	})
	if err != nil {
		slog.Error("mini app: create purchase", "error", err, "method", req.PaymentMethod, "months", req.Months)
		if h.writeIntegrationPurchaseError(w, sess, err) {
			return
		}
		h.writeError(w, http.StatusInternalServerError, "purchase_failed", "Не удалось создать оплату")
		return
	}

	action := paymentLaunchAction(invoiceType)

	h.writeJSON(w, http.StatusOK, map[string]any{
		"ok": true,
		"data": purchaseResponse{
			Action:     action,
			URL:        paymentURL,
			PurchaseID: purchaseID,
		},
	})
}

func (h *Handler) handleCreatePurchaseV2(w http.ResponseWriter, r *http.Request, sess *session, customer *database.Customer) {
	var req purchaseRequest
	if err := h.decodeJSONRequest(w, r, 4096, &req); err != nil {
		h.writeError(w, http.StatusBadRequest, "invalid_request", "Invalid request")
		return
	}
	activeSubscription, _, err := h.loadCustomerSubscriptions(r.Context(), customer)
	if err != nil || activeSubscription == nil {
		h.writeError(w, http.StatusInternalServerError, "subscription_failed", "Не удалось определить подписку")
		return
	}

	var (
		plan                  checkoutPlan
		price                 int
		purchaseKind          = database.PurchaseKindSubscription
		extraDevices          int
		extraTrafficBytes     int64
		extraTrafficUnlimited bool
		deviceExpiresAt       *time.Time
		deviceQuoteTime       time.Time
		deviceLimit           *int
		trafficLimit          *int64
		purchaseMonths        int
		purchaseDays          int
		planID                string
		isFreePlan            bool
		freePlanOnce          bool
		invoiceType           database.InvoiceType
		p2pDestination        database.P2PDestinationSnapshot
	)

	pack, hasPack := h.devicePackForRequest(req.DevicePackID)
	trafficPack, hasTrafficPack := h.trafficPackForRequest(req.TrafficPackID)
	if strings.TrimSpace(req.DevicePackID) != "" && !hasPack {
		h.writeError(w, http.StatusBadRequest, "unsupported_device_pack", "Пакет устройств недоступен")
		return
	}
	if strings.TrimSpace(req.TrafficPackID) != "" && !hasTrafficPack {
		h.writeError(w, http.StatusBadRequest, "unsupported_traffic_pack", "Пакет трафика недоступен")
		return
	}
	if req.DeviceOnly && req.TrafficOnly {
		h.writeError(w, http.StatusBadRequest, "invalid_purchase", "Выберите один тип докупки")
		return
	}
	if (req.DeviceOnly && hasTrafficPack) || (req.TrafficOnly && hasPack) {
		h.writeError(w, http.StatusBadRequest, "invalid_purchase", "Дополнения вместе с подпиской оплачиваются в общем заказе")
		return
	}
	if req.DeviceOnly {
		if !hasPack {
			h.writeError(w, http.StatusBadRequest, "device_pack_required", "Выберите пакет устройств")
			return
		}
		if h.remnawaveClient == nil {
			h.writeError(w, http.StatusServiceUnavailable, "panel_unavailable", "Панель временно недоступна")
			return
		}
		panelState, stateErr := h.panelStateForCustomerSubscription(r.Context(), customer, activeSubscription)
		if stateErr != nil || panelState == nil || !panelState.Active {
			h.writeError(w, http.StatusBadRequest, "active_subscription_required", "Докупка доступна только для активной подписки")
			return
		}
		if panelState.DeviceLimit <= 0 {
			h.writeError(w, http.StatusBadRequest, "unlimited_devices", "У подписки уже нет ограничения по устройствам")
			return
		}
		purchaseKind = database.PurchaseKindExtraDevices
		deviceExpiresAt = panelState.ExpireAt
		deviceQuoteTime = time.Now().UTC()
		if deviceExpiresAt == nil || !deviceExpiresAt.After(deviceQuoteTime) {
			h.writeError(w, http.StatusBadRequest, "active_subscription_required", "Срок подписки истёк")
			return
		}
	} else if req.TrafficOnly {
		if !hasTrafficPack {
			h.writeError(w, http.StatusBadRequest, "traffic_pack_required", "Выберите пакет трафика")
			return
		}
		panelState, stateErr := h.panelStateForCustomerSubscription(r.Context(), customer, activeSubscription)
		if stateErr != nil || panelState == nil || !panelState.Active {
			h.writeError(w, http.StatusBadRequest, "active_subscription_required", "Докупка доступна только для активной подписки")
			return
		}
		if panelState.TrafficLimitBytes <= 0 {
			h.writeError(w, http.StatusBadRequest, "unlimited_traffic", "У подписки уже безлимитный трафик")
			return
		}
		purchaseKind = database.PurchaseKindExtraTraffic
	} else {
		var ok bool
		plan, ok = h.checkoutPlanForRequest(req.PlanID, req.Months)
		if !ok {
			h.writeError(w, http.StatusBadRequest, "unsupported_plan", "Unsupported plan")
			return
		}
		isFreePlan = plan.PriceRub == 0 && plan.PriceStars == 0
		freePlanOnce = isFreePlan && plan.FreeOneTime
		purchaseMonths = plan.Months
		purchaseDays = plan.Days
		planID = plan.ID
		trafficLimit = &plan.TrafficLimitBytes
		if hasTrafficPack && plan.TrafficLimitBytes <= 0 {
			h.writeError(w, http.StatusBadRequest, "unlimited_traffic", "Для этого тарифа трафик уже безлимитный")
			return
		}
		if hasTrafficPack {
			panelState, stateErr := h.panelStateForCustomerSubscription(r.Context(), customer, activeSubscription)
			if stateErr != nil {
				h.writeError(w, http.StatusServiceUnavailable, "panel_unavailable", "Не удалось проверить текущий трафик")
				return
			}
			if panelState != nil && panelState.Active && panelState.TrafficLimitBytes <= 0 {
				h.writeError(w, http.StatusBadRequest, "unlimited_traffic", "У подписки уже безлимитный трафик")
				return
			}
		}
		combinedDeviceLimit := plan.DeviceLimitCount
		if hasPack {
			if combinedDeviceLimit <= 0 {
				h.writeError(w, http.StatusBadRequest, "unlimited_devices", "Для этого тарифа устройства уже безлимитны")
				return
			}
			// Devices are a separate, expiring entitlement; the plan keeps its base limit.
		}
		deviceLimit = &combinedDeviceLimit
		if hasPack {
			panelState, stateErr := h.panelStateForCustomerSubscription(r.Context(), customer, activeSubscription)
			if stateErr != nil {
				h.writeError(w, http.StatusServiceUnavailable, "panel_unavailable", "Не удалось рассчитать срок устройств")
				return
			}
			if panelState != nil && panelState.Active && panelState.DeviceLimit <= 0 {
				h.writeError(w, http.StatusBadRequest, "unlimited_devices", "У подписки уже нет ограничения по устройствам")
				return
			}
			// Quote coverage and cost at the same instant, including half-unit rounding.
			deviceQuoteTime = time.Now().UTC()
			start := deviceQuoteTime
			if panelState != nil && panelState.ExpireAt != nil && panelState.ExpireAt.After(start) {
				start = *panelState.ExpireAt
			}
			end := devicePackPlanEnd(start, plan, config.DaysInMonth())
			deviceExpiresAt = &end
		}
	}

	needsPayment := req.DeviceOnly || req.TrafficOnly || hasPack || hasTrafficPack || !isFreePlan
	if needsPayment {
		invoiceType, err = mapPaymentMethod(req.PaymentMethod)
		if err != nil {
			h.writeError(w, http.StatusBadRequest, "unsupported_payment_method", "Unsupported payment method")
			return
		}
		allowedMethods, methodsErr := h.availablePaymentMethods(r.Context(), customer)
		if methodsErr != nil {
			slog.Error("mini app: resolve payment methods", "error", methodsErr)
			h.writeError(w, http.StatusInternalServerError, "payment_config_failed", "Failed to resolve payment methods")
			return
		}
		if !allowedMethods[req.PaymentMethod] {
			h.writeError(w, http.StatusBadRequest, "unsupported_payment_method", "Unsupported payment method")
			return
		}
		if invoiceType == database.InvoiceTypeP2P {
			p2pDestination, err = h.p2pDestinationForRequest(req.P2PDestinationID, req.P2PSenderReference)
			if err != nil {
				h.writeError(w, http.StatusBadRequest, "invalid_p2p_request", err.Error())
				return
			}
		}
		if hasPack {
			price = checkoutDevicePrice(pack, invoiceType, deviceExpiresAt, deviceQuoteTime)
			if price <= 0 {
				h.writeError(w, http.StatusBadRequest, "invalid_device_price", "Не удалось рассчитать стоимость устройств")
				return
			}
			extraDevices = pack.Devices
		}
		if hasTrafficPack {
			extraTrafficUnlimited = trafficPack.TrafficGB == 0
			if !extraTrafficUnlimited {
				extraTrafficBytes = int64(trafficPack.TrafficGB) * 1024 * 1024 * 1024
			}
			if invoiceType == database.InvoiceTypeTelegram {
				price += trafficPack.PriceStars
			} else {
				price += trafficPack.PriceRub
			}
		}
		if !req.DeviceOnly && !req.TrafficOnly && !isFreePlan {
			planPrice, amountOK := checkoutAmountForPlan(plan, invoiceType)
			if !amountOK {
				h.writeError(w, http.StatusBadRequest, "unsupported_plan", "Unsupported plan")
				return
			}
			price += planPrice
		}
	} else {
		invoiceType = database.InvoiceTypeFree
	}

	if isFreePlan && !req.TrafficOnly && !req.DeviceOnly {
		if eligibilityErr := h.paymentService.ValidateFreePlanEligibility(r.Context(), customer.ID, plan.ID, freePlanOnce, activeSubscription); eligibilityErr != nil {
			switch {
			case errors.Is(eligibilityErr, payment.ErrFreePlanAlreadyUsed):
				h.writeError(w, http.StatusConflict, "free_plan_already_used", "Этот бесплатный тариф можно получить только один раз")
			case errors.Is(eligibilityErr, payment.ErrFreePlanTooEarly):
				h.writeError(w, http.StatusConflict, "free_plan_too_early", "Повторное получение доступно за 7 дней до окончания подписки")
			default:
				slog.Error("mini app: validate free plan", "error", eligibilityErr, "plan_id", plan.ID)
				h.writeError(w, http.StatusInternalServerError, "free_plan_failed", "Не удалось проверить бесплатный тариф")
			}
			return
		}
	}

	var promo *database.PromoCode
	if req.PromoCode != "" && price > 0 {
		unlockPromo := lockPromoPurchase(req.PromoCode)
		defer unlockPromo()

		promo, normalizedCode, promoErrCode, err := h.resolvePromoCode(r.Context(), customer.ID, req.PromoCode)
		if err != nil {
			slog.Error("mini app: resolve promo code", "error", err, "method", req.PaymentMethod, "months", req.Months)
			h.writeError(w, http.StatusInternalServerError, "promo_failed", promoErrorMessage("promo_failed"))
			return
		}
		if promoErrCode != "" {
			h.writeError(w, http.StatusBadRequest, promoErrCode, promoErrorMessage(promoErrCode))
			return
		}
		if promo.RewardType != "discount" {
			h.writeError(w, http.StatusBadRequest, "promo_reward_requires_activation", promoErrorMessage("promo_reward_requires_activation"))
			return
		}

		req.PromoCode = normalizedCode
		price = applyDiscount(price, promo.DiscountPercent)
	}

	ctxWithProfile := contextWithSessionTelegramProfile(r.Context(), sess)
	req.RecurringConsent = h.runtimeSettings != nil && h.runtimeSettings.FeatureEnabled("recurring_payments") &&
		purchaseKind == database.PurchaseKindSubscription && !isFreePlan && price > 0 && purchaseMonths > 0 && purchaseDays == 0 &&
		!hasPack && !hasTrafficPack && !req.DeviceOnly && !req.TrafficOnly &&
		(invoiceType == database.InvoiceTypeYookasa || invoiceType == database.InvoiceTypeCloudPayments ||
			invoiceType == database.InvoiceTypeFreeKassa || invoiceType == database.InvoiceTypeWata ||
			invoiceType == database.InvoiceTypeLava || invoiceType == database.InvoiceTypePlatega ||
			invoiceType == database.InvoiceTypeRollyPay || invoiceType == database.InvoiceTypeCisPay)
	if req.RecurringConsent && (invoiceType == database.InvoiceTypeCloudPayments || invoiceType == database.InvoiceTypeWata) && h.runtimeSettings != nil && h.runtimeSettings.FeatureEnabled("recurring_payments") && !recurringPhonePattern.MatchString(strings.TrimSpace(req.RecurringPhone)) {
		h.writeError(w, http.StatusBadRequest, "recurring_phone_required", "Укажите телефон в международном формате для автопродления")
		return
	}
	paymentURL, purchaseID, err := h.paymentService.CreatePurchaseWithOptions(ctxWithProfile, float64(price), purchaseMonths, customer, invoiceType, payment.CreatePurchaseOptions{
		PaymentMethodID: req.PaymentMethod, PaymentChannel: req.PaymentChannel,
		DurationDays:          purchaseDays,
		SubscriptionID:        &activeSubscription.ID,
		AgreementAccepted:     true,
		RecurringConsent:      req.RecurringConsent,
		RecurringPhone:        strings.TrimSpace(req.RecurringPhone),
		PlanID:                planID,
		TrafficLimitBytes:     trafficLimit,
		DeviceLimitCount:      deviceLimit,
		PurchaseKind:          purchaseKind,
		ExtraDevices:          extraDevices,
		ExtraTrafficBytes:     extraTrafficBytes,
		ExtraTrafficUnlimited: extraTrafficUnlimited,
		DeviceExpiresAt:       deviceExpiresAt,
		IsFreePlan:            isFreePlan,
		FreePlanOneTime:       freePlanOnce,
		PromoCodeID:           promoCodeIDOrNil(promo),
		PromoCodeCode:         req.PromoCode,
		PromoDiscountPercent:  promoDiscountPercentOrZero(promo),
		P2PSenderReference:    strings.TrimSpace(req.P2PSenderReference),
		P2PDestination:        p2pDestination,
		ReturnTarget:          req.ReturnTarget,
		ReceiptEmail:          req.ReceiptEmail,
		ClientIP:              publicRequestIP(r),
	})
	if err != nil {
		if errors.Is(err, payment.ErrFreePlanAlreadyUsed) {
			h.writeError(w, http.StatusConflict, "free_plan_already_used", "Этот бесплатный тариф можно получить только один раз")
			return
		}
		if errors.Is(err, payment.ErrFreePlanTooEarly) {
			h.writeError(w, http.StatusConflict, "free_plan_too_early", "Повторное получение доступно за 7 дней до окончания подписки")
			return
		}
		if errors.Is(err, database.ErrInsufficientBalance) {
			h.writeError(w, http.StatusConflict, "insufficient_balance", "Недостаточно средств на балансе")
			return
		}
		slog.Error("mini app: create purchase", "error", err, "method", req.PaymentMethod, "months", req.Months)
		if h.writeIntegrationPurchaseError(w, sess, err) {
			return
		}
		h.writeError(w, http.StatusInternalServerError, "purchase_failed", "Не удалось создать оплату")
		return
	}

	action := paymentLaunchAction(invoiceType)

	h.writeJSON(w, http.StatusOK, map[string]any{
		"ok": true,
		"data": purchaseResponse{
			Action:     action,
			URL:        paymentURL,
			PurchaseID: purchaseID,
		},
	})
}

func (h *Handler) handleWalletWithdraw(w http.ResponseWriter, r *http.Request, _ *session, customer *database.Customer) {
	if r.Method != http.MethodPost {
		h.writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "Method not allowed")
		return
	}
	settings := runtimeconfig.DefaultSettings().Referrals
	if h.runtimeSettings != nil {
		settings = h.runtimeSettings.Snapshot().Referrals
	}
	if !settings.WithdrawalsEnabled || h.walletRepository == nil {
		h.writeError(w, http.StatusServiceUnavailable, "withdrawals_disabled", "Вывод средств временно недоступен")
		return
	}
	var req walletWithdrawalRequest
	if err := h.decodeJSONRequest(w, r, 4096, &req); err != nil {
		h.writeError(w, http.StatusBadRequest, "invalid_request", "Некорректный запрос")
		return
	}
	amountCents := int64(math.Round(req.AmountRub * 100))
	if amountCents <= 0 || amountCents < int64(settings.MinimumWithdrawalRub)*100 {
		h.writeError(w, http.StatusBadRequest, "withdrawal_too_small", fmt.Sprintf("Минимальная сумма вывода — %d ₽", settings.MinimumWithdrawalRub))
		return
	}
	item, err := h.walletRepository.CreateWithdrawal(r.Context(), customer.ID, amountCents, req.PayoutDetails)
	if err != nil {
		if errors.Is(err, database.ErrInsufficientBalance) {
			h.writeError(w, http.StatusConflict, "insufficient_balance", "Недостаточно средств на балансе")
			return
		}
		slog.Error("mini app: create balance withdrawal", "error", err, "customer_id", utils.MaskHalfInt64(customer.ID))
		h.writeError(w, http.StatusBadRequest, "withdrawal_failed", "Не удалось создать заявку на вывод")
		return
	}
	h.writeJSON(w, http.StatusOK, map[string]any{"ok": true, "data": item})
}

func (h *Handler) handleAdminWithdrawalResolve(w http.ResponseWriter, r *http.Request, sess *session, _ *database.Customer) {
	if !sess.isAdministrator() {
		h.writeError(w, http.StatusForbidden, "forbidden", "Access denied")
		return
	}
	if r.Method != http.MethodPost {
		h.writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "Method not allowed")
		return
	}
	if h.walletRepository == nil {
		h.writeError(w, http.StatusServiceUnavailable, "withdrawal_unavailable", "Заявки на вывод недоступны")
		return
	}
	var req adminWithdrawalResolveRequest
	if err := h.decodeJSONRequest(w, r, 2048, &req); err != nil || req.ID <= 0 {
		h.writeError(w, http.StatusBadRequest, "invalid_request", "Некорректная заявка")
		return
	}
	if err := h.walletRepository.ResolveWithdrawal(r.Context(), req.ID, sess.User.ID, req.Approve); err != nil {
		if errors.Is(err, database.ErrWithdrawalAlreadyResolved) {
			h.writeError(w, http.StatusConflict, "withdrawal_resolved", "Заявка уже обработана")
			return
		}
		slog.Error("mini app: resolve withdrawal", "error", err, "withdrawal_id", req.ID)
		h.writeError(w, http.StatusInternalServerError, "withdrawal_resolve_failed", "Не удалось обработать заявку")
		return
	}
	if item, err := h.walletRepository.GetWithdrawal(r.Context(), req.ID); err == nil && item != nil {
		if err := h.refreshWithdrawalNotification(r.Context(), item); err != nil {
			slog.Warn("mini app: refresh withdrawal notification", "withdrawal_id", req.ID, "error", err)
		}
	}
	payload, err := h.buildAdminPayload(r.Context())
	if err != nil {
		h.writeError(w, http.StatusInternalServerError, "admin_refresh_failed", "Не удалось обновить админку")
		return
	}
	h.writeJSON(w, http.StatusOK, map[string]any{"ok": true, "data": payload})
}

func (h *Handler) handleCreateGiftPurchase(w http.ResponseWriter, r *http.Request, sess *session, customer *database.Customer) {
	if r.Method != http.MethodPost {
		h.writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "Method not allowed")
		return
	}
	var req giftPurchaseRequest
	if err := h.decodeJSONRequest(w, r, 4096, &req); err != nil {
		h.writeError(w, http.StatusBadRequest, "invalid_request", "Некорректный запрос")
		return
	}
	username := database.NormalizeTelegramUsername(req.Username)
	inlineID := uuid.Nil
	if req.InlineGiftID != "" {
		parsed, parseErr := uuid.Parse(req.InlineGiftID)
		if parseErr != nil {
			h.writeError(w, http.StatusBadRequest, "invalid_inline_gift", "Подарок не найден")
			return
		}
		inlineID = parsed
		draft, findErr := h.purchaseRepository.FindInlineGift(r.Context(), inlineID)
		if findErr != nil || draft == nil || draft.SenderTelegramID != customer.TelegramID || draft.PlanID != req.PlanID || draft.PurchaseID != nil {
			h.writeError(w, http.StatusConflict, "invalid_inline_gift", "Подарок уже оплачен или недоступен")
			return
		}
		username = payment.InlineGiftRecipient(inlineID)
	}
	if inlineID == uuid.Nil && !telegramGiftUsernamePattern.MatchString(username) {
		h.writeError(w, http.StatusBadRequest, "invalid_gift_username", "Введите корректный Telegram username")
		return
	}
	if inlineID == uuid.Nil && database.NormalizeTelegramUsername(sess.User.Username) == username {
		h.writeError(w, http.StatusBadRequest, "gift_to_self", "Нельзя подарить подписку самому себе")
		return
	}
	plan, ok := h.checkoutPlanForRequest(req.PlanID, req.Months)
	if !ok || (plan.PriceRub <= 0 && plan.PriceStars <= 0) {
		h.writeError(w, http.StatusBadRequest, "unsupported_plan", "Этот тариф нельзя подарить")
		return
	}
	invoiceType, err := mapPaymentMethod(req.PaymentMethod)
	if err != nil {
		h.writeError(w, http.StatusBadRequest, "unsupported_payment_method", "Этот способ оплаты недоступен")
		return
	}
	allowedMethods, err := h.availablePaymentMethods(r.Context(), customer)
	if err != nil {
		h.writeError(w, http.StatusInternalServerError, "payment_config_failed", "Не удалось определить способы оплаты")
		return
	}
	if !allowedMethods[req.PaymentMethod] {
		h.writeError(w, http.StatusBadRequest, "unsupported_payment_method", "Этот способ оплаты недоступен")
		return
	}
	p2pDestination := database.P2PDestinationSnapshot{}
	if invoiceType == database.InvoiceTypeP2P {
		p2pDestination, err = h.p2pDestinationForRequest(req.P2PDestinationID, req.P2PSenderReference)
		if err != nil {
			h.writeError(w, http.StatusBadRequest, "invalid_p2p_request", err.Error())
			return
		}
	}
	price, ok := checkoutAmountForPlan(plan, invoiceType)
	if !ok || price <= 0 {
		h.writeError(w, http.StatusBadRequest, "unsupported_plan", "Этот тариф нельзя подарить")
		return
	}
	var promo *database.PromoCode
	if req.PromoCode != "" {
		unlockPromo := lockPromoPurchase(req.PromoCode)
		defer unlockPromo()

		var normalizedCode, promoErrCode string
		var promoErr error
		promo, normalizedCode, promoErrCode, promoErr = h.resolvePromoCode(r.Context(), customer.ID, req.PromoCode)
		if promoErr != nil {
			slog.Error("mini app: resolve gift promo code", "error", promoErr, "method", req.PaymentMethod, "months", req.Months)
			h.writeError(w, http.StatusInternalServerError, "promo_failed", promoErrorMessage("promo_failed"))
			return
		}
		if promoErrCode != "" {
			h.writeError(w, http.StatusBadRequest, promoErrCode, promoErrorMessage(promoErrCode))
			return
		}
		if promo.RewardType != "discount" {
			h.writeError(w, http.StatusBadRequest, "promo_reward_requires_activation", promoErrorMessage("promo_reward_requires_activation"))
			return
		}

		req.PromoCode = normalizedCode
		price = applyDiscount(price, promo.DiscountPercent)
	}
	var recipient *database.Customer
	if inlineID == uuid.Nil {
		recipient, err = h.customerRepository.FindByTelegramUsername(r.Context(), username)
		if err != nil {
			h.writeError(w, http.StatusInternalServerError, "gift_recipient_failed", "Не удалось проверить получателя")
			return
		}
	}
	if recipient != nil && recipient.ID == customer.ID {
		h.writeError(w, http.StatusBadRequest, "gift_to_self", "Нельзя подарить подписку самому себе")
		return
	}
	var recipientID *int64
	if recipient != nil {
		recipientID = &recipient.ID
	}
	token := uuid.New()
	if inlineID != uuid.Nil {
		token = inlineID
		reserved, reserveErr := h.purchaseRepository.ReserveInlineGiftCheckout(r.Context(), inlineID, customer.TelegramID, plan.ID)
		if reserveErr != nil || !reserved {
			h.writeError(w, http.StatusConflict, "inline_gift_checkout_started", "Оплата этого подарка уже открыта")
			return
		}
		defer func() {
			cleanupCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = h.purchaseRepository.ReleaseInlineGiftCheckout(cleanupCtx, inlineID)
		}()
	}
	ctxWithProfile := contextWithSessionTelegramProfile(r.Context(), sess)
	paymentURL, purchaseID, err := h.paymentService.CreatePurchaseWithOptions(ctxWithProfile, float64(price), plan.Months, customer, invoiceType, payment.CreatePurchaseOptions{
		PaymentMethodID: req.PaymentMethod, PaymentChannel: req.PaymentChannel,
		DurationDays:            plan.Days,
		AgreementAccepted:       true,
		PlanID:                  plan.ID,
		TrafficLimitBytes:       &plan.TrafficLimitBytes,
		DeviceLimitCount:        &plan.DeviceLimitCount,
		PurchaseKind:            database.PurchaseKindGift,
		PromoCodeID:             promoCodeIDOrNil(promo),
		PromoCodeCode:           req.PromoCode,
		PromoDiscountPercent:    promoDiscountPercentOrZero(promo),
		GiftRecipientUsername:   username,
		GiftRecipientCustomerID: recipientID,
		GiftToken:               &token,
		P2PSenderReference:      strings.TrimSpace(req.P2PSenderReference),
		P2PDestination:          p2pDestination,
		ReturnTarget:            req.ReturnTarget,
		ReceiptEmail:            req.ReceiptEmail,
		ClientIP:                publicRequestIP(r),
	})
	if err != nil {
		if errors.Is(err, database.ErrInsufficientBalance) {
			h.writeError(w, http.StatusConflict, "insufficient_balance", "Недостаточно средств на балансе")
			return
		}
		slog.Error("mini app: create gift purchase", "error", err, "method", req.PaymentMethod, "months", req.Months)
		if h.writeIntegrationPurchaseError(w, sess, err) {
			return
		}
		h.writeError(w, http.StatusInternalServerError, "gift_purchase_failed", "Не удалось создать оплату подарка")
		return
	}
	if inlineID != uuid.Nil {
		bound, bindErr := h.purchaseRepository.BindInlineGiftPurchase(r.Context(), inlineID, purchaseID)
		if bindErr != nil || !bound {
			slog.Error("mini app: bind inline gift purchase failed", "error", bindErr, "purchase_id", purchaseID)
			h.writeError(w, http.StatusInternalServerError, "gift_purchase_failed", "Не удалось завершить подготовку подарка")
			return
		}
	}
	action := paymentLaunchAction(invoiceType)

	h.writeJSON(w, http.StatusOK, map[string]any{
		"ok":   true,
		"data": purchaseResponse{Action: action, URL: paymentURL, PurchaseID: purchaseID},
	})
}

func (h *Handler) handleGiftSeen(w http.ResponseWriter, r *http.Request, _ *session, customer *database.Customer) {
	if r.Method != http.MethodPost {
		h.writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "Method not allowed")
		return
	}
	var req giftSeenRequest
	if err := h.decodeJSONRequest(w, r, 2048, &req); err != nil || req.PurchaseID <= 0 {
		h.writeError(w, http.StatusBadRequest, "invalid_request", "Некорректный подарок")
		return
	}
	if err := h.paymentService.MarkGiftReceiptSeen(r.Context(), req.PurchaseID, customer); err != nil {
		h.writeError(w, http.StatusInternalServerError, "gift_seen_failed", "Не удалось закрыть уведомление")
		return
	}
	h.writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (h *Handler) handleApplyPromoCode(w http.ResponseWriter, r *http.Request, sess *session, customer *database.Customer) {
	var req promoCodeApplyRequest
	if err := h.decodeJSONRequest(w, r, 2048, &req); err != nil {
		h.writeError(w, http.StatusBadRequest, "invalid_request", "Invalid request")
		return
	}

	promo, normalizedCode, promoErrCode, err := h.resolvePromoCode(r.Context(), customer.ID, req.Code)
	if err != nil {
		slog.Error("mini app: apply promo code", "error", err, "telegramId", utils.MaskHalfInt64(sess.User.ID))
		h.writeError(w, http.StatusInternalServerError, "promo_failed", promoErrorMessage("promo_failed"))
		return
	}
	if promoErrCode != "" {
		h.writeError(w, http.StatusBadRequest, promoErrCode, promoErrorMessage(promoErrCode))
		return
	}

	h.writeJSON(w, http.StatusOK, map[string]any{
		"ok": true,
		"data": promoCodePayload{
			IsActive:        promo.IsActive,
			UpdatedAt:       promo.UpdatedAt.UTC().Format(time.RFC3339Nano),
			ID:              promo.ID,
			Code:            normalizedCode,
			DiscountPercent: promo.DiscountPercent,
			RewardType:      promo.RewardType,
			RewardValue:     promo.RewardValue,
			RewardTrafficGB: promo.RewardTrafficGB,
			ExpiresAt:       formatOptionalTime(timeOrNil(promo.ExpiresAt)),
			MaxRedemptions:  optionalIntValue(promo.MaxRedemptions),
			RedemptionCount: promo.RedemptionCount,
			Status:          promoStatus(promo, time.Now().UTC()),
			CreatedAt:       promo.CreatedAt.UTC().Format(time.RFC3339),
		},
	})
}

func (h *Handler) handleAdminCreatePromoCode(w http.ResponseWriter, r *http.Request, sess *session, customer *database.Customer) {
	if !sess.isAdministrator() {
		h.writeError(w, http.StatusForbidden, "forbidden", "Access denied")
		return
	}
	if h.promoCodeRepository == nil {
		h.writeError(w, http.StatusServiceUnavailable, "promo_unavailable", promoErrorMessage("promo_unavailable"))
		return
	}

	var req promoCodeCreateRequest
	if err := h.decodeJSONRequest(w, r, 4096, &req); err != nil {
		h.writeError(w, http.StatusBadRequest, "invalid_request", "Invalid request")
		return
	}

	code := database.NormalizePromoCode(req.Code)
	if code == "" {
		h.writeError(w, http.StatusBadRequest, "promo_code_required", promoErrorMessage("promo_code_required"))
		return
	}
	if !database.IsValidPromoCode(code) {
		h.writeError(w, http.StatusBadRequest, "promo_invalid_format", promoErrorMessage("promo_invalid_format"))
		return
	}
	reward := &database.PromoCode{DiscountPercent: req.DiscountPercent, RewardType: req.RewardType, RewardValue: req.RewardValue, RewardTrafficGB: req.RewardTrafficGB}
	if err := database.NormalizePromoReward(reward); err != nil {
		h.writeError(w, http.StatusBadRequest, "promo_invalid_reward", promoErrorMessage("promo_invalid_reward"))
		return
	}
	if req.MaxRedemptions < 0 {
		h.writeError(w, http.StatusBadRequest, "promo_invalid_limit", promoErrorMessage("promo_invalid_limit"))
		return
	}

	expiresAt, err := parsePromoExpiry(req.ExpiresAt)
	if err != nil || (expiresAt != nil && !expiresAt.After(time.Now().UTC())) {
		h.writeError(w, http.StatusBadRequest, "promo_invalid_expiry", promoErrorMessage("promo_invalid_expiry"))
		return
	}

	var maxRedemptions *int
	if req.MaxRedemptions > 0 {
		maxRedemptions = &req.MaxRedemptions
	}

	_, err = h.promoCodeRepository.Create(r.Context(), &database.PromoCode{
		Code:                code,
		DiscountPercent:     req.DiscountPercent,
		RewardType:          reward.RewardType,
		RewardValue:         reward.RewardValue,
		RewardTrafficGB:     reward.RewardTrafficGB,
		IsActive:            true,
		ExpiresAt:           expiresAt,
		MaxRedemptions:      maxRedemptions,
		CreatedByTelegramID: sess.User.ID,
	})
	if err != nil {
		switch {
		case errors.Is(err, database.ErrPromoCodeAlreadyExists):
			h.writeError(w, http.StatusConflict, "promo_already_exists", promoErrorMessage("promo_already_exists"))
			return
		case errors.Is(err, database.ErrPromoCodeInvalidFormat):
			h.writeError(w, http.StatusBadRequest, "promo_invalid_format", promoErrorMessage("promo_invalid_format"))
			return
		default:
			slog.Error("mini app: create promo code", "error", err, "telegramId", utils.MaskHalfInt64(sess.User.ID))
			h.writeError(w, http.StatusInternalServerError, "promo_create_failed", promoErrorMessage("promo_create_failed"))
			return
		}
	}

	payload, err := h.buildAdminPayload(r.Context())
	if err != nil {
		slog.Error("mini app: build admin payload after promo create", "error", err, "telegramId", utils.MaskHalfInt64(sess.User.ID))
		h.writeError(w, http.StatusInternalServerError, "promo_create_failed", promoErrorMessage("promo_create_failed"))
		return
	}

	h.writeJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"message": "promo_created",
		"data":    payload,
	})
}

func (h *Handler) handleAdminValidatePromoCode(w http.ResponseWriter, r *http.Request, sess *session, customer *database.Customer) {
	if !sess.isAdministrator() {
		h.writeError(w, http.StatusForbidden, "forbidden", "Access denied")
		return
	}

	var req promoCodeApplyRequest
	if err := h.decodeJSONRequest(w, r, 2048, &req); err != nil {
		h.writeError(w, http.StatusBadRequest, "invalid_request", "Invalid request")
		return
	}

	promo, normalizedCode, promoErrCode, err := h.resolvePromoCode(r.Context(), 0, req.Code)
	if err != nil {
		slog.Error("mini app: validate promo widget code", "error", err, "telegramId", utils.MaskHalfInt64(sess.User.ID))
		h.writeError(w, http.StatusInternalServerError, "promo_failed", promoErrorMessage("promo_failed"))
		return
	}
	if promoErrCode != "" {
		h.writeError(w, http.StatusBadRequest, promoErrCode, promoErrorMessage(promoErrCode))
		return
	}

	h.writeJSON(w, http.StatusOK, map[string]any{
		"ok": true,
		"data": promoCodePayload{
			IsActive:        promo.IsActive,
			UpdatedAt:       promo.UpdatedAt.UTC().Format(time.RFC3339Nano),
			ID:              promo.ID,
			Code:            normalizedCode,
			DiscountPercent: promo.DiscountPercent,
			RewardType:      promo.RewardType,
			RewardValue:     promo.RewardValue,
			RewardTrafficGB: promo.RewardTrafficGB,
			ExpiresAt:       formatOptionalTime(timeOrNil(promo.ExpiresAt)),
			MaxRedemptions:  optionalIntValue(promo.MaxRedemptions),
			RedemptionCount: promo.RedemptionCount,
			Status:          promoStatus(promo, time.Now().UTC()),
			CreatedAt:       promo.CreatedAt.UTC().Format(time.RFC3339),
		},
	})
}

func (h *Handler) handleAdminDeletePromoCode(w http.ResponseWriter, r *http.Request, sess *session, customer *database.Customer) {
	if !sess.isAdministrator() {
		h.writeError(w, http.StatusForbidden, "forbidden", "Access denied")
		return
	}
	if h.promoCodeRepository == nil {
		h.writeError(w, http.StatusServiceUnavailable, "promo_unavailable", promoErrorMessage("promo_unavailable"))
		return
	}

	var req promoCodeDeleteRequest
	if err := h.decodeJSONRequest(w, r, 2048, &req); err != nil {
		h.writeError(w, http.StatusBadRequest, "invalid_request", "Invalid request")
		return
	}
	if req.ID <= 0 {
		h.writeError(w, http.StatusBadRequest, "promo_delete_failed", promoErrorMessage("promo_delete_failed"))
		return
	}

	if err := h.promoCodeRepository.Delete(r.Context(), req.ID); err != nil {
		if errors.Is(err, database.ErrPromoCodePendingReward) {
			h.writeError(w, http.StatusConflict, "promo_pending_reward", promoErrorMessage("promo_pending_reward"))
			return
		}
		slog.Error("mini app: delete promo code", "error", err, "telegramId", utils.MaskHalfInt64(sess.User.ID), "promoId", req.ID)
		h.writeError(w, http.StatusInternalServerError, "promo_delete_failed", promoErrorMessage("promo_delete_failed"))
		return
	}

	payload, err := h.buildAdminPayload(r.Context())
	if err != nil {
		slog.Error("mini app: build admin payload after promo delete", "error", err, "telegramId", utils.MaskHalfInt64(sess.User.ID))
		h.writeError(w, http.StatusInternalServerError, "promo_delete_failed", promoErrorMessage("promo_delete_failed"))
		return
	}

	h.writeJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"message": "promo_deleted",
		"data":    payload,
	})
}

func (h *Handler) handleAdminFindSubscription(w http.ResponseWriter, r *http.Request, sess *session, customer *database.Customer) {
	if !sess.isAdministrator() {
		h.writeError(w, http.StatusForbidden, "forbidden", "Access denied")
		return
	}
	if h.remnawaveClient == nil {
		h.writeError(w, http.StatusServiceUnavailable, "subscription_rebind_failed", "Subscription service is unavailable")
		return
	}

	var req adminSubscriptionFindRequest
	if err := h.decodeJSONRequest(w, r, 2048, &req); err != nil {
		h.writeError(w, http.StatusBadRequest, "invalid_subscription_query", "Invalid subscription query")
		return
	}
	query := strings.TrimSpace(req.Query)
	if query == "" || len(query) > 128 {
		h.writeError(w, http.StatusBadRequest, "invalid_subscription_query", "Enter a panel ID or username")
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	subscription, err := h.remnawaveClient.FindUserByIDOrUsername(ctx, query)
	if err != nil {
		if errors.Is(err, remnawave.ErrAdminSubscriptionNotFound) {
			h.writeError(w, http.StatusNotFound, "subscription_not_found", "Subscription not found")
			return
		}
		slog.Error("mini app: find admin subscription", "error", err, "telegramId", utils.MaskHalfInt64(sess.User.ID))
		h.writeError(w, http.StatusBadGateway, "subscription_rebind_failed", "Failed to load subscription")
		return
	}

	h.writeJSON(w, http.StatusOK, map[string]any{
		"ok":   true,
		"data": adminSubscriptionToPayload(subscription),
	})
}

func (h *Handler) handleAdminSubscriptionTarget(w http.ResponseWriter, r *http.Request, sess *session, customer *database.Customer) {
	if !sess.isAdministrator() {
		h.writeError(w, http.StatusForbidden, "forbidden", "Access denied")
		return
	}
	if h.customerRepository == nil || h.subscriptionRepository == nil {
		h.writeError(w, http.StatusServiceUnavailable, "subscription_rebind_failed", "Subscription service is unavailable")
		return
	}

	var req adminSubscriptionTargetRequest
	if err := h.decodeJSONRequest(w, r, 2048, &req); err != nil {
		h.writeError(w, http.StatusBadRequest, "invalid_request", "Invalid request")
		return
	}
	userUUID, err := parseAdminSubscriptionUUID(req.UserUUID)
	if err != nil || (req.UserID <= 0 && userUUID == uuid.Nil) || req.TargetTelegramID <= 0 {
		h.writeError(w, http.StatusBadRequest, "invalid_request", "Invalid subscription or Telegram ID")
		return
	}

	targetCustomer, err := h.customerRepository.FindByTelegramId(r.Context(), req.TargetTelegramID)
	if err != nil {
		slog.Error("mini app: load subscription transfer target", "error", err, "targetTelegramId", utils.MaskHalfInt64(req.TargetTelegramID))
		h.writeError(w, http.StatusInternalServerError, "subscription_rebind_failed", "Failed to load target account")
		return
	}
	if targetCustomer == nil {
		h.writeError(w, http.StatusNotFound, "target_not_registered", "Target account must start the bot first")
		return
	}
	if _, err := h.subscriptionRepository.EnsurePrimary(r.Context(), targetCustomer); err != nil {
		slog.Error("mini app: ensure subscription transfer target", "error", err, "targetTelegramId", utils.MaskHalfInt64(req.TargetTelegramID))
		h.writeError(w, http.StatusInternalServerError, "subscription_rebind_failed", "Failed to load target subscriptions")
		return
	}
	items, err := h.subscriptionRepository.ListByCustomer(r.Context(), targetCustomer.ID)
	if err != nil {
		slog.Error("mini app: list subscription transfer target", "error", err, "targetTelegramId", utils.MaskHalfInt64(req.TargetTelegramID))
		h.writeError(w, http.StatusInternalServerError, "subscription_rebind_failed", "Failed to load target subscriptions")
		return
	}

	payload := buildAdminSubscriptionTargetPayload(req.TargetTelegramID, items, req.UserID, userUUID, req.SubscriptionLink)
	h.writeJSON(w, http.StatusOK, map[string]any{"ok": true, "data": payload})
}

func parseAdminSubscriptionUUID(value string) (uuid.UUID, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return uuid.Nil, nil
	}
	return uuid.Parse(value)
}

func buildAdminSubscriptionTargetPayload(telegramID int64, subscriptions []database.CustomerSubscription, userID int64, userUUID uuid.UUID, subscriptionLink string) adminSubscriptionTargetPayload {
	payload := adminSubscriptionTargetPayload{
		TelegramID: telegramID,
		Maximum:    database.MaxCustomerSubscriptions,
		CanAdd:     len(subscriptions) < database.MaxCustomerSubscriptions,
		Items:      make([]adminSubscriptionTargetItemPayload, 0, len(subscriptions)),
	}
	now := time.Now().UTC()
	sourceLink := strings.TrimSpace(subscriptionLink)
	for _, subscription := range subscriptions {
		status := "empty"
		expiresAt := ""
		if subscription.ExpireAt != nil {
			expiresAt = subscription.ExpireAt.UTC().Format(time.RFC3339)
			if subscription.ExpireAt.After(now) {
				status = "active"
			} else {
				status = "inactive"
			}
		}
		matchesSource := (userID > 0 && subscription.PanelUserID != nil && *subscription.PanelUserID == userID) ||
			(userUUID != uuid.Nil && subscription.PanelUserUUID != nil && *subscription.PanelUserUUID == userUUID) ||
			(sourceLink != "" && subscription.SubscriptionLink != nil && strings.TrimSpace(*subscription.SubscriptionLink) == sourceLink)
		payload.Items = append(payload.Items, adminSubscriptionTargetItemPayload{
			ID: subscription.ID, Name: subscription.DisplayName, Position: subscription.Position,
			IsPrimary: subscription.IsPrimary, Status: status, ExpiresAt: expiresAt, MatchesSource: matchesSource,
		})
	}
	return payload
}

func (h *Handler) handleAdminRebindSubscription(w http.ResponseWriter, r *http.Request, sess *session, customer *database.Customer) {
	if !sess.isAdministrator() {
		h.writeError(w, http.StatusForbidden, "forbidden", "Access denied")
		return
	}
	if h.remnawaveClient == nil || h.customerRepository == nil || h.subscriptionRepository == nil || h.telegramBot == nil {
		h.writeError(w, http.StatusServiceUnavailable, "subscription_rebind_failed", "Subscription service is unavailable")
		return
	}

	var req adminSubscriptionRebindRequest
	if err := h.decodeJSONRequest(w, r, 2048, &req); err != nil {
		h.writeError(w, http.StatusBadRequest, "invalid_request", "Invalid request")
		return
	}
	userUUID, err := parseAdminSubscriptionUUID(req.UserUUID)
	if err != nil || (req.UserID <= 0 && userUUID == uuid.Nil) || req.TargetTelegramID <= 0 || req.TargetSubscriptionID < 0 {
		h.writeError(w, http.StatusBadRequest, "invalid_request", "Invalid subscription or Telegram ID")
		return
	}

	targetCustomer, err := h.customerRepository.FindByTelegramId(r.Context(), req.TargetTelegramID)
	if err != nil {
		slog.Error("mini app: load subscription transfer target", "error", err, "targetTelegramId", utils.MaskHalfInt64(req.TargetTelegramID))
		h.writeError(w, http.StatusInternalServerError, "subscription_rebind_failed", "Failed to load target account")
		return
	}
	if targetCustomer == nil {
		h.writeError(w, http.StatusNotFound, "target_not_registered", "Target account must start the bot first")
		return
	}
	if _, err := h.subscriptionRepository.EnsurePrimary(r.Context(), targetCustomer); err != nil {
		slog.Error("mini app: ensure subscription transfer target", "error", err, "targetTelegramId", utils.MaskHalfInt64(req.TargetTelegramID))
		h.writeError(w, http.StatusInternalServerError, "subscription_rebind_failed", "Failed to load target subscriptions")
		return
	}

	var targetSubscription *database.CustomerSubscription
	if req.TargetSubscriptionID > 0 {
		targetSubscription, err = h.subscriptionRepository.FindForCustomer(r.Context(), targetCustomer.ID, req.TargetSubscriptionID)
		if err != nil {
			slog.Error("mini app: load subscription transfer destination", "error", err, "targetTelegramId", utils.MaskHalfInt64(req.TargetTelegramID))
			h.writeError(w, http.StatusInternalServerError, "subscription_rebind_failed", "Failed to load target subscription")
			return
		}
		if targetSubscription == nil {
			h.writeError(w, http.StatusBadRequest, "subscription_target_invalid", "Select a subscription to replace")
			return
		}
	} else {
		targetSubscriptions, err := h.subscriptionRepository.ListByCustomer(r.Context(), targetCustomer.ID)
		if err != nil {
			slog.Error("mini app: count subscription transfer target", "error", err, "targetTelegramId", utils.MaskHalfInt64(req.TargetTelegramID))
			h.writeError(w, http.StatusInternalServerError, "subscription_rebind_failed", "Failed to load target subscriptions")
			return
		}
		if len(targetSubscriptions) >= database.MaxCustomerSubscriptions {
			h.writeError(w, http.StatusConflict, "subscription_target_full", "Target account already has three subscriptions")
			return
		}
	}
	if h.purchaseRepository != nil {
		pendingCreatedAfter := time.Now().UTC().Add(-adminRebindPendingWindow)
		sourceSubscriptions, err := h.subscriptionRepository.ListByPanelIdentity(r.Context(), req.UserID, userUUID, req.SubscriptionLink)
		if err != nil {
			slog.Error("mini app: load source subscription payments", "error", err, "userId", req.UserID)
			h.writeError(w, http.StatusInternalServerError, "subscription_rebind_failed", "Failed to check subscription payments")
			return
		}
		for _, sourceSubscription := range sourceSubscriptions {
			hasPending, err := h.purchaseRepository.HasPendingPurchaseBySubscriptionSince(r.Context(), sourceSubscription.CustomerID, sourceSubscription.ID, pendingCreatedAfter)
			if err != nil {
				slog.Error("mini app: check source subscription payments", "error", err, "subscriptionId", sourceSubscription.ID)
				h.writeError(w, http.StatusInternalServerError, "subscription_rebind_failed", "Failed to check subscription payments")
				return
			}
			if hasPending {
				h.writeError(w, http.StatusConflict, "subscription_source_pending", "Source subscription has a pending payment")
				return
			}
		}
		if targetSubscription != nil {
			hasPending, err := h.purchaseRepository.HasPendingPurchaseBySubscriptionSince(r.Context(), targetCustomer.ID, targetSubscription.ID, pendingCreatedAfter)
			if err != nil {
				slog.Error("mini app: check target subscription payments", "error", err, "subscriptionId", targetSubscription.ID)
				h.writeError(w, http.StatusInternalServerError, "subscription_rebind_failed", "Failed to check subscription payments")
				return
			}
			if hasPending {
				h.writeError(w, http.StatusConflict, "subscription_target_pending", "Target subscription has a pending payment")
				return
			}
		}
	}

	profileCtx, profileCancel := context.WithTimeout(r.Context(), 8*time.Second)
	targetChat, err := h.telegramBot.GetChat(profileCtx, &bot.GetChatParams{ChatID: req.TargetTelegramID})
	profileCancel()
	if err != nil || targetChat == nil {
		slog.Warn("mini app: load subscription transfer Telegram profile", "error", err, "targetTelegramId", utils.MaskHalfInt64(req.TargetTelegramID))
		h.writeError(w, http.StatusConflict, "target_not_registered", "Target account must open the bot and send /start")
		return
	}
	targetDescription := remnawave.FormatTelegramDescription(
		buildTelegramDisplayName(targetChat.FirstName, targetChat.LastName),
		targetChat.Username,
	)

	adminSubscriptionRebindLock.Lock()
	defer adminSubscriptionRebindLock.Unlock()

	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	replaceUserID, replaceUserUUID := customerSubscriptionIdentity(targetSubscription)
	if replaceUserID <= 0 && replaceUserUUID == uuid.Nil && targetSubscription != nil && targetSubscription.SubscriptionLink != nil {
		replaced, findErr := h.remnawaveClient.FindUserBySubscriptionLink(ctx, *targetSubscription.SubscriptionLink)
		if findErr != nil && !errors.Is(findErr, remnawave.ErrAdminSubscriptionNotFound) {
			slog.Error("mini app: resolve replacement subscription", "error", findErr, "subscriptionId", targetSubscription.ID)
			h.writeError(w, http.StatusBadGateway, "subscription_rebind_failed", "Failed to load target subscription")
			return
		}
		if replaced != nil {
			replaceUserID = replaced.ID
			replaceUserUUID = replaced.UUID
		}
	}
	if replaceUserID == req.UserID || (userUUID != uuid.Nil && replaceUserUUID == userUUID) {
		replaceUserID = 0
		replaceUserUUID = uuid.Nil
	}

	rebindResult, err := h.remnawaveClient.RebindUserTelegramID(
		ctx,
		req.UserID,
		userUUID,
		req.TargetTelegramID,
		targetDescription,
		replaceUserID,
		replaceUserUUID,
	)
	if err != nil {
		switch {
		case errors.Is(err, remnawave.ErrAdminSubscriptionNotFound):
			h.writeError(w, http.StatusNotFound, "subscription_not_found", "Subscription not found")
		default:
			slog.Error("mini app: rebind admin subscription", "error", err, "targetTelegramId", utils.MaskHalfInt64(req.TargetTelegramID))
			h.writeError(w, http.StatusBadGateway, "subscription_rebind_failed", "Failed to rebind subscription")
		}
		return
	}
	updated := rebindResult.Subscription
	previousTelegramID := rebindResult.PreviousTelegramID

	oldTelegramID := int64(0)
	if previousTelegramID != nil {
		oldTelegramID = *previousTelegramID
	}
	_, err = h.subscriptionRepository.TransferPanelSubscription(
		ctx,
		updated.ID,
		updated.UUID,
		oldTelegramID,
		targetCustomer.ID,
		req.TargetSubscriptionID,
		updated.Username,
		updated.SubscriptionLink,
		updated.ExpireAt,
	)
	if err != nil {
		rollbackCtx, rollbackCancel := context.WithTimeout(context.Background(), 15*time.Second)
		rollbackErr := h.remnawaveClient.RestoreAdminRebind(rollbackCtx, req.UserID, userUUID, previousTelegramID, rebindResult.PreviousDescription, rebindResult.DisplacedSubscription)
		rollbackCancel()
		if rollbackErr != nil {
			slog.Error("mini app: rollback admin subscription rebind", "error", rollbackErr, "userUuid", userUUID.String())
		}
		slog.Error("mini app: transfer subscription owner", "error", err, "targetTelegramId", utils.MaskHalfInt64(req.TargetTelegramID))
		if errors.Is(err, database.ErrSubscriptionLimitReached) {
			h.writeError(w, http.StatusConflict, "subscription_target_full", "Target account already has three subscriptions")
			return
		}
		if errors.Is(err, database.ErrSubscriptionTransferTarget) {
			h.writeError(w, http.StatusBadRequest, "subscription_target_invalid", "Select a subscription to replace")
			return
		}
		h.writeError(w, http.StatusInternalServerError, "subscription_rebind_failed", "Failed to save subscription owner")
		return
	}

	slog.Info(
		"mini app: admin subscription rebound",
		"adminTelegramId", utils.MaskHalfInt64(sess.User.ID),
		"oldTelegramId", utils.MaskHalfInt64(oldTelegramID),
		"newTelegramId", utils.MaskHalfInt64(req.TargetTelegramID),
		"userId", req.UserID,
		"userUuid", userUUID.String(),
		"displacedSubscription", rebindResult.DisplacedSubscription != nil,
	)
	h.writeJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"message": "subscription_rebound",
		"data":    adminSubscriptionToPayload(updated),
	})
}

func adminSubscriptionToPayload(subscription *remnawave.AdminSubscription) adminSubscriptionPayload {
	if subscription == nil {
		return adminSubscriptionPayload{}
	}

	payload := adminSubscriptionPayload{
		ID:                subscription.ID,
		Username:          subscription.Username,
		CurrentTelegramID: subscription.TelegramID,
		Status:            subscription.Status,
		SubscriptionLink:  subscription.SubscriptionLink,
	}
	if subscription.UUID != uuid.Nil {
		payload.UserUUID = subscription.UUID.String()
	}
	if !subscription.ExpireAt.IsZero() {
		payload.ExpiresAt = subscription.ExpireAt.UTC().Format(time.RFC3339)
	}
	return payload
}

func (h *Handler) handleAdminSettingsUpdate(w http.ResponseWriter, r *http.Request, sess *session, customer *database.Customer) {
	if !sess.isAdministrator() {
		h.writeError(w, http.StatusForbidden, "forbidden", "Access denied")
		return
	}
	if h.runtimeSettings == nil {
		h.writeError(w, http.StatusServiceUnavailable, "settings_unavailable", "Runtime settings are unavailable")
		return
	}

	previousDeviceMode := h.runtimeSettings.FeatureEnabled("personal_device_profiles")
	var req adminSettingsUpdateRequest
	if err := h.decodeJSONRequest(w, r, 1<<20, &req); err != nil {
		h.writeError(w, http.StatusBadRequest, "invalid_request", "Invalid settings")
		return
	}
	var settings runtimeconfig.Settings
	var err error
	if req.Section == "" && sess.access().IsOwner {
		settings, err = h.runtimeSettings.Update(r.Context(), req.Settings, sess.User.ID)
	} else {
		fields, known := adminSettingsFields[req.Section]
		if !known || !sess.canAdmin(req.Section) {
			h.writeError(w, http.StatusForbidden, "forbidden", "Нет доступа к настройкам раздела")
			return
		}
		settings, err = h.runtimeSettings.UpdateFields(r.Context(), req.Settings, fields, sess.User.ID)
	}
	if err != nil {
		slog.Warn("mini app: invalid runtime settings", "error", err, "telegramId", utils.MaskHalfInt64(sess.User.ID))
		h.writeError(w, http.StatusBadRequest, "invalid_settings", err.Error())
		return
	}
	if previousDeviceMode != settings.Features["personal_device_profiles"] && h.remnawaveClient != nil {
		h.remnawaveClient.NotifyDeviceProfileSettingsChanged()
	}
	if h.realtime != nil {
		h.realtime.publish()
	}
	if req.Section != "interactive" && h.translation != nil {
		h.translation.SetActiveLanguage(settings.Localization.Language)
		h.applyTelegramLocalization(r.Context())
	}

	h.writeJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"message": "settings_updated",
		"data":    adminSettingsForAccess(settings, sess.access()),
	})
}

func (h *Handler) handleAdminServerVisibility(w http.ResponseWriter, r *http.Request, sess *session, _ *database.Customer) {
	if !sess.isAdministrator() {
		h.writeError(w, http.StatusForbidden, "forbidden", "Access denied")
		return
	}
	if r.Method != http.MethodPost {
		h.writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "Method not allowed")
		return
	}
	if h.runtimeSettings == nil {
		h.writeError(w, http.StatusServiceUnavailable, "settings_unavailable", "Runtime settings are unavailable")
		return
	}
	var req struct {
		ID     string `json:"id"`
		Hidden bool   `json:"hidden"`
	}
	if err := h.decodeJSONRequest(w, r, 2048, &req); err != nil {
		h.writeError(w, http.StatusBadRequest, "invalid_request", "Invalid server visibility")
		return
	}
	if err := h.runtimeSettings.SetServerNodeHidden(r.Context(), req.ID, req.Hidden, sess.User.ID); err != nil {
		h.writeError(w, http.StatusBadRequest, "invalid_server", err.Error())
		return
	}
	h.landingNodesMu.Lock()
	h.landingNodes = nil
	h.landingNodesCheckedAt = time.Time{}
	h.landingNodesMu.Unlock()
	if h.realtime != nil {
		h.realtime.publish()
	}
	h.writeJSON(w, http.StatusOK, map[string]any{"ok": true, "data": map[string]any{"id": req.ID, "hidden": req.Hidden}})
}

func (h *Handler) applyTelegramLocalization(ctx context.Context) {
	if h.telegramBot == nil || h.translation == nil {
		return
	}
	startDescription, connectDescription := translation.CommandDescriptions(h.translation.ActiveLanguage())
	commands := []models.BotCommand{
		{Command: "start", Description: startDescription},
		{Command: "connect", Description: connectDescription},
	}
	for _, languageCode := range []string{"", "ru", "en", "fa"} {
		if _, err := h.telegramBot.SetMyCommands(ctx, &bot.SetMyCommandsParams{Commands: commands, LanguageCode: languageCode}); err != nil {
			slog.Warn("mini app: update localized bot commands failed", "languageCode", languageCode, "error", err)
		}
	}
	if config.GetMiniAppURL() == "" {
		return
	}
	_, err := h.telegramBot.SetChatMenuButton(ctx, &bot.SetChatMenuButtonParams{
		MenuButton: &models.MenuButtonWebApp{
			Type:   models.MenuButtonTypeWebApp,
			Text:   h.translation.GetText(h.translation.ActiveLanguage(), "web_app_button_text"),
			WebApp: models.WebAppInfo{URL: config.GetMiniAppURL()},
		},
	})
	if err != nil {
		slog.Warn("mini app: update localized menu button failed", "error", err)
	}
}

func (h *Handler) handleAdminIntegrationUpdate(w http.ResponseWriter, r *http.Request, sess *session, customer *database.Customer) {
	if !sess.isAdministrator() {
		h.writeError(w, http.StatusForbidden, "forbidden", "Access denied")
		return
	}
	if h.integrationSettings == nil {
		h.writeError(w, http.StatusServiceUnavailable, "integrations_unavailable", "Интеграции недоступны")
		return
	}
	var req adminIntegrationUpdateRequest
	if err := h.decodeJSONRequest(w, r, 64<<10, &req); err != nil {
		h.writeError(w, http.StatusBadRequest, "invalid_request", "Некорректные настройки")
		return
	}
	if strings.TrimSpace(req.Provider) == integrations.ProviderSupportAI {
		h.writeError(w, http.StatusBadRequest, "invalid_integration", "Используйте настройки во вкладке ИИ")
		return
	}
	if strings.TrimSpace(req.Provider) == integrations.ProviderSMTP {
		h.writeError(w, http.StatusBadRequest, "invalid_integration", "Используйте настройки почты в разделе Рассылка → Рассылка по почте")
		return
	}
	if !sess.canAdmin(adminIntegrationPermission(req.Provider)) {
		h.writeError(w, http.StatusForbidden, "forbidden", "Нет доступа к этой интеграции")
		return
	}
	view, err := h.integrationSettings.Update(r.Context(), strings.TrimSpace(req.Provider), integrations.UpdateInput{Enabled: req.Enabled, Fields: req.Fields}, sess.User.ID)
	if err != nil {
		h.writeError(w, http.StatusBadRequest, "invalid_integration", err.Error())
		return
	}
	response := map[string]any{"ok": true, "message": "integration_updated", "data": view}
	// Checkout keeps its methods in the bootstrap snapshot. Return the current
	// customer's methods so saving an integration updates checkout immediately.
	if methods, err := h.availablePaymentMethods(r.Context(), customer); err == nil {
		order := runtimeconfig.DefaultPaymentMethodOrder()
		if h.runtimeSettings != nil {
			order = h.runtimeSettings.Snapshot().PaymentMethodOrder
		}
		response["paymentMethods"] = h.mapPaymentMethods(methods, order)
	} else {
		slog.Warn("mini app: refresh payment methods after integration update failed", "error", err)
	}
	h.writeJSON(w, http.StatusOK, response)
}

func (h *Handler) handleAdminMoyNalogState(w http.ResponseWriter, r *http.Request, sess *session, customer *database.Customer) {
	if !sess.isAdministrator() {
		h.writeError(w, http.StatusForbidden, "forbidden", "Access denied")
		return
	}
	state, err := h.adminMoyNalogState(r.Context())
	if err != nil {
		h.writeError(w, http.StatusInternalServerError, "moynalog_state_failed", "Не удалось загрузить журнал чеков")
		return
	}
	h.writeJSON(w, http.StatusOK, map[string]any{"ok": true, "data": state})
}

func (h *Handler) handleAdminMoyNalogTest(w http.ResponseWriter, r *http.Request, sess *session, customer *database.Customer) {
	if !sess.isAdministrator() {
		h.writeError(w, http.StatusForbidden, "forbidden", "Access denied")
		return
	}
	if h.paymentService == nil {
		h.writeError(w, http.StatusServiceUnavailable, "moynalog_unavailable", "Интеграция недоступна")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 35*time.Second)
	defer cancel()
	if err := h.paymentService.TestMoyNalogConnection(ctx); err != nil {
		h.writeError(w, http.StatusBadRequest, "moynalog_connection_failed", err.Error())
		return
	}
	h.writeJSON(w, http.StatusOK, map[string]any{"ok": true, "message": "moynalog_connected"})
}

func (h *Handler) handleAdminMoyNalogRetry(w http.ResponseWriter, r *http.Request, sess *session, customer *database.Customer) {
	if !sess.isAdministrator() {
		h.writeError(w, http.StatusForbidden, "forbidden", "Access denied")
		return
	}
	var req adminMoyNalogRetryRequest
	if err := h.decodeJSONRequest(w, r, 8<<10, &req); err != nil || req.PurchaseID <= 0 {
		h.writeError(w, http.StatusBadRequest, "invalid_request", "Некорректный номер покупки")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 45*time.Second)
	defer cancel()
	if err := h.paymentService.RetryMoyNalogReceipt(ctx, req.PurchaseID); err != nil {
		h.writeError(w, http.StatusBadRequest, "moynalog_retry_failed", err.Error())
		return
	}
	state, err := h.adminMoyNalogState(r.Context())
	if err != nil {
		h.writeError(w, http.StatusInternalServerError, "moynalog_state_failed", "Чек отправлен, но журнал не обновился")
		return
	}
	h.writeJSON(w, http.StatusOK, map[string]any{"ok": true, "message": "moynalog_receipt_retried", "data": state})
}

func (h *Handler) adminMoyNalogState(ctx context.Context) (adminMoyNalogPayload, error) {
	result := adminMoyNalogPayload{Receipts: []database.MoyNalogReceipt{}}
	if h.integrationSettings != nil {
		for _, view := range h.integrationSettings.ListAdmin() {
			if view.ID == integrations.ProviderMoyNalog {
				copy := view
				result.Integration = &copy
				break
			}
		}
	}
	if h.paymentService == nil {
		return result, nil
	}
	receipts, err := h.paymentService.MoyNalogReceipts(ctx, 30)
	if err != nil {
		return result, err
	}
	result.Receipts = receipts
	return result, nil
}

func (h *Handler) handlePaymentIntegrationWebhook(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost || h.integrationSettings == nil || h.paymentService == nil {
		h.writeError(w, http.StatusNotFound, "not_found", "Not found")
		return
	}
	parts := strings.Split(strings.Trim(strings.TrimPrefix(r.URL.Path, "/api/payments/webhook/"), "/"), "/")
	if len(parts) != 2 {
		h.writeError(w, http.StatusNotFound, "not_found", "Not found")
		return
	}
	provider, token := parts[0], parts[1]
	expected := h.integrationSettings.WebhookToken(provider)
	if expected == "" || subtle.ConstantTimeCompare([]byte(token), []byte(expected)) != 1 {
		h.writeError(w, http.StatusUnauthorized, "invalid_webhook", "Invalid webhook")
		return
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
	if err != nil {
		h.writeError(w, http.StatusBadRequest, "invalid_webhook", "Invalid webhook")
		return
	}
	form := url.Values{}
	if provider == integrations.ProviderFreeKassa || provider == integrations.ProviderKassaAI || provider == integrations.ProviderPally || provider == integrations.ProviderCloudPayments {
		form, err = url.ParseQuery(string(raw))
		if err != nil {
			h.writeError(w, http.StatusBadRequest, "invalid_webhook", "Invalid webhook")
			return
		}
	}
	ack, err := h.paymentService.ProcessExternalWebhook(r.Context(), provider, r.Header, raw, form)
	if err != nil {
		slog.Warn("payment integration webhook rejected", "provider", provider, "error", err)
		status := http.StatusBadRequest
		if provider == integrations.ProviderLaveshka && !errors.Is(err, integrations.ErrInvalidLaveshkaWebhook) || provider == integrations.ProviderPayHot && !errors.Is(err, integrations.ErrInvalidPayHotWebhook) || provider == integrations.ProviderSmerch && !errors.Is(err, integrations.ErrInvalidSmerchWebhook) {
			// A storage, API or fulfilment failure must cause the provider to retry delivery.
			status = http.StatusInternalServerError
		}
		h.writeError(w, status, "invalid_webhook", "Invalid webhook")
		return
	}
	if provider == integrations.ProviderCloudPayments {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
	} else {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	}
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(ack))
}

func (h *Handler) handleAdminEventResolve(w http.ResponseWriter, r *http.Request, sess *session, customer *database.Customer) {
	if !sess.isAdministrator() {
		h.writeError(w, http.StatusForbidden, "forbidden", "Access denied")
		return
	}
	if h.errorReporter == nil {
		h.writeError(w, http.StatusServiceUnavailable, "diagnostics_unavailable", "Diagnostics are unavailable")
		return
	}

	var req adminEventResolveRequest
	if err := h.decodeJSONRequest(w, r, 2048, &req); err != nil || req.ID <= 0 {
		h.writeError(w, http.StatusBadRequest, "invalid_request", "Invalid event")
		return
	}
	if err := h.errorReporter.Resolve(r.Context(), req.ID); err != nil {
		slog.Error("mini app: resolve operational event", "error", err, "eventId", req.ID)
		h.writeError(w, http.StatusInternalServerError, "event_resolve_failed", "Failed to resolve event")
		return
	}

	h.writeJSON(w, http.StatusOK, map[string]any{"ok": true, "message": "event_resolved"})
}

func (h *Handler) handleAdminWebPushState(w http.ResponseWriter, r *http.Request, sess *session, _ *database.Customer) {
	if !sess.isAdministrator() {
		h.writeError(w, http.StatusForbidden, "forbidden", "Access denied")
		return
	}
	if r.Method != http.MethodPost {
		h.writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "Method not allowed")
		return
	}
	if h.webPush == nil {
		h.writeJSON(w, http.StatusOK, map[string]any{"ok": true, "data": webpush.State{}})
		return
	}
	state, err := h.webPush.State(r.Context())
	if err != nil {
		slog.Error("mini app: load admin web push state", "error", err)
		h.writeError(w, http.StatusInternalServerError, "push_state_failed", "Не удалось загрузить настройки уведомлений")
		return
	}
	h.writeJSON(w, http.StatusOK, map[string]any{"ok": true, "data": state})
}

func (h *Handler) handleAdminWebPushSubscribe(w http.ResponseWriter, r *http.Request, sess *session, _ *database.Customer) {
	if !sess.isAdministrator() {
		h.writeError(w, http.StatusForbidden, "forbidden", "Access denied")
		return
	}
	if r.Method != http.MethodPost {
		h.writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "Method not allowed")
		return
	}
	if h.webPush == nil {
		h.writeError(w, http.StatusServiceUnavailable, "push_unavailable", "Push-уведомления временно недоступны")
		return
	}
	var req adminWebPushSubscriptionRequest
	if err := h.decodeJSONRequest(w, r, 8192, &req); err != nil {
		h.writeError(w, http.StatusBadRequest, "invalid_push_subscription", "Некорректная подписка на уведомления")
		return
	}
	if err := h.webPush.Subscribe(r.Context(), webpush.SubscriptionInput{
		Endpoint:  req.Endpoint,
		P256DH:    req.Keys.P256DH,
		Auth:      req.Keys.Auth,
		UserAgent: r.UserAgent(),
	}); err != nil {
		slog.Warn("mini app: subscribe admin web push", "error", err)
		h.writeError(w, http.StatusBadRequest, "push_subscribe_failed", "Не удалось включить уведомления")
		return
	}
	state, err := h.webPush.State(r.Context())
	if err != nil {
		h.writeError(w, http.StatusInternalServerError, "push_state_failed", "Не удалось обновить настройки уведомлений")
		return
	}
	h.writeJSON(w, http.StatusOK, map[string]any{"ok": true, "data": state})
}

func (h *Handler) handleAdminWebPushUnsubscribe(w http.ResponseWriter, r *http.Request, sess *session, _ *database.Customer) {
	if !sess.isAdministrator() {
		h.writeError(w, http.StatusForbidden, "forbidden", "Access denied")
		return
	}
	if r.Method != http.MethodPost {
		h.writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "Method not allowed")
		return
	}
	if h.webPush == nil {
		h.writeError(w, http.StatusServiceUnavailable, "push_unavailable", "Push-уведомления временно недоступны")
		return
	}
	var req adminWebPushUnsubscribeRequest
	if err := h.decodeJSONRequest(w, r, 4096, &req); err != nil {
		h.writeError(w, http.StatusBadRequest, "invalid_push_subscription", "Некорректная подписка на уведомления")
		return
	}
	if err := h.webPush.Unsubscribe(r.Context(), req.Endpoint); err != nil {
		slog.Warn("mini app: unsubscribe admin web push", "error", err)
		h.writeError(w, http.StatusBadRequest, "push_unsubscribe_failed", "Не удалось отключить уведомления")
		return
	}
	state, err := h.webPush.State(r.Context())
	if err != nil {
		h.writeError(w, http.StatusInternalServerError, "push_state_failed", "Не удалось обновить настройки уведомлений")
		return
	}
	h.writeJSON(w, http.StatusOK, map[string]any{"ok": true, "data": state})
}

func (h *Handler) handleAdminWebPushTest(w http.ResponseWriter, r *http.Request, sess *session, _ *database.Customer) {
	if !sess.isAdministrator() {
		h.writeError(w, http.StatusForbidden, "forbidden", "Access denied")
		return
	}
	if r.Method != http.MethodPost {
		h.writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "Method not allowed")
		return
	}
	if h.webPush == nil {
		h.writeError(w, http.StatusServiceUnavailable, "push_unavailable", "Push-уведомления временно недоступны")
		return
	}
	if err := h.webPush.Notify(r.Context(), adminnotify.Event{
		Title: "Тестовое уведомление",
		Body:  "Push-уведомления Link-Bot работают",
		URL:   config.AdminURL("push"),
		Tag:   fmt.Sprintf("admin-push-test-%d", time.Now().UnixNano()),
	}); err != nil {
		slog.Warn("mini app: test admin web push", "error", err)
		if errors.Is(err, webpush.ErrSubscriptionExpired) || errors.Is(err, webpush.ErrNoSubscriptions) {
			h.writeError(w, http.StatusConflict, "push_subscription_stale", "Подписка устарела и будет подключена заново")
			return
		}
		h.writeError(w, http.StatusBadGateway, "push_test_failed", "Не удалось отправить тестовое уведомление")
		return
	}
	h.writeJSON(w, http.StatusOK, map[string]any{"ok": true, "message": "Тестовое уведомление отправлено"})
}

func (h *Handler) handleCancelPurchase(w http.ResponseWriter, r *http.Request, sess *session, customer *database.Customer) {
	var req purchaseActionRequest
	if err := h.decodeJSONRequest(w, r, 4096, &req); err != nil {
		h.writeError(w, http.StatusBadRequest, "invalid_request", "Некорректный запрос")
		return
	}

	purchase, err := h.purchaseRepository.FindById(r.Context(), req.PurchaseID)
	if err != nil {
		slog.Error("mini app: find purchase for cancel", "error", err, "purchaseId", req.PurchaseID)
		h.writeError(w, http.StatusInternalServerError, "purchase_lookup_failed", "Не удалось получить оплату")
		return
	}
	if purchase == nil || purchase.CustomerID != customer.ID {
		h.writeError(w, http.StatusNotFound, "purchase_not_found", "Оплата не найдена")
		return
	}

	status := purchase.Status
	if purchase.Status == database.PurchaseStatusPending || purchase.Status == database.PurchaseStatusNew {
		switch purchase.InvoiceType {
		case database.InvoiceTypeYookasa:
			if purchase.YookasaID == nil {
				if err := h.paymentService.CancelYookassaPayment(purchase.ID); err != nil {
					slog.Error("mini app: cancel yookassa purchase", "error", err, "purchaseId", purchase.ID)
					h.writeError(w, http.StatusInternalServerError, "cancel_failed", "Не удалось отменить оплату")
					return
				}
				status = database.PurchaseStatusCancel
				break
			}
			// A started payment can still succeed at YooKassa. Do not stop
			// tracking it until the provider reports a final status.
			resolvedStatus, syncErr := h.paymentService.SyncYookassaPurchaseStatus(r.Context(), purchase.ID)
			if syncErr != nil {
				slog.Warn("mini app: check yookassa purchase before cancel", "error", syncErr, "purchaseId", purchase.ID)
				h.writeError(w, http.StatusBadGateway, "payment_status_unknown", "Не удалось проверить статус оплаты. Повторите позже")
				return
			}
			status = resolvedStatus
		default:
			if err := h.purchaseRepository.UpdateFields(r.Context(), purchase.ID, map[string]any{"status": database.PurchaseStatusCancel}); err != nil {
				slog.Error("mini app: cancel purchase", "error", err, "purchaseId", purchase.ID)
				h.writeError(w, http.StatusInternalServerError, "cancel_failed", "Не удалось отменить оплату")
				return
			}
			status = database.PurchaseStatusCancel
		}
	}

	h.writeJSON(w, http.StatusOK, map[string]any{
		"ok": true,
		"data": purchaseActionResponse{
			Status: string(status),
		},
	})
}

func (h *Handler) handleToggleAutoPayment(w http.ResponseWriter, r *http.Request, sess *session, customer *database.Customer) {
	var req autoPaymentToggleRequest
	if err := h.decodeJSONRequest(w, r, 2048, &req); err != nil {
		h.writeError(w, http.StatusBadRequest, "invalid_request", "Некорректный запрос")
		return
	}

	method, err := h.customerRepository.FindRecurringMethod(r.Context(), customer.ID)
	if err != nil {
		h.writeError(w, http.StatusInternalServerError, "payments_failed", "Не удалось загрузить способ оплаты")
		return
	}
	if req.Enabled && method == nil {
		h.writeError(w, http.StatusBadRequest, "payment_method_required", "Сначала оплатите подписку способом с поддержкой рекуррентных платежей")
		return
	}
	if req.Enabled && method != nil && !method.Enabled && integrations.ProviderManagesRecurring(method.Provider) {
		h.writeError(w, http.StatusBadRequest, "new_payment_required", "Для повторного включения оформите новую подписку")
		return
	}
	if !req.Enabled {
		err = h.paymentService.DisableRecurringMethod(r.Context(), customer.ID)
	} else {
		err = h.customerRepository.SetRecurringEnabled(r.Context(), customer.ID, true)
	}
	if err != nil {
		slog.Error("mini app: toggle autopay", "error", err, "customerId", utils.MaskHalfInt64(customer.ID))
		h.writeError(w, http.StatusInternalServerError, "payments_failed", "Не удалось обновить автоплатеж")
		return
	}

	updatedCustomer, err := h.customerRepository.FindById(r.Context(), customer.ID)
	if err != nil || updatedCustomer == nil {
		h.writeError(w, http.StatusInternalServerError, "payments_failed", "Не удалось обновить платежи")
		return
	}

	payload, err := h.buildPaymentsPayload(r.Context(), updatedCustomer)
	if err != nil {
		h.writeError(w, http.StatusInternalServerError, "payments_failed", "Не удалось обновить платежи")
		return
	}

	h.writeJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"message": "autopay_updated",
		"data":    payload,
	})
}

func (h *Handler) handleRemovePaymentMethod(w http.ResponseWriter, r *http.Request, sess *session, customer *database.Customer) {
	if err := h.paymentService.DisableRecurringMethod(r.Context(), customer.ID); err != nil {
		h.writeError(w, http.StatusBadGateway, "payments_failed", "Не удалось отключить автопродление у платёжной системы")
		return
	}
	method, err := h.customerRepository.FindRecurringMethod(r.Context(), customer.ID)
	if err != nil {
		h.writeError(w, http.StatusInternalServerError, "payments_failed", "Не удалось удалить способ оплаты")
		return
	}
	if method != nil {
		if err := h.customerRepository.RevokeRecurringEnrollment(r.Context(), method.SourcePurchaseID); err != nil {
			h.writeError(w, http.StatusInternalServerError, "payments_failed", "Не удалось удалить способ оплаты")
			return
		}
	}
	hadRealPaymentMethod := customer.YookasaPaymentMethodID != nil && *customer.YookasaPaymentMethodID != uuid.Nil
	updates := map[string]any{
		"autopay_enabled":                 false,
		"autopay_plan_months":             nil,
		"yookasa_payment_method_id":       nil,
		"yookasa_payment_method_type":     nil,
		"yookasa_payment_method_title":    nil,
		"yookasa_payment_method_saved_at": nil,
		"yookasa_last_charge_at":          nil,
		"yookasa_last_charge_status":      nil,
		"yookasa_last_charge_error":       nil,
	}

	if err := h.customerRepository.UpdateFields(r.Context(), customer.ID, updates); err != nil {
		slog.Error("mini app: remove payment method", "error", err, "customerId", utils.MaskHalfInt64(customer.ID))
		h.writeError(w, http.StatusInternalServerError, "payments_failed", "Не удалось удалить способ оплаты")
		return
	}
	if err := h.customerRepository.RemoveRecurringMethod(r.Context(), customer.ID); err != nil {
		h.writeError(w, http.StatusInternalServerError, "payments_failed", "Не удалось удалить способ оплаты")
		return
	}

	updatedCustomer, err := h.customerRepository.FindById(r.Context(), customer.ID)
	if err != nil || updatedCustomer == nil {
		h.writeError(w, http.StatusInternalServerError, "payments_failed", "Не удалось обновить платежи")
		return
	}

	payload, err := h.buildPaymentsPayload(r.Context(), updatedCustomer)
	if err != nil {
		h.writeError(w, http.StatusInternalServerError, "payments_failed", "Не удалось обновить платежи")
		return
	}
	if !hadRealPaymentMethod && config.PaymentMethodDemoEnabled() {
		payload.HasPaymentMethod = false
		payload.AutoPaymentEnabled = false
		payload.Method = nil
	}

	h.writeJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"message": "payment_method_removed",
		"data":    payload,
	})
}

func (h *Handler) handleDeleteDevice(w http.ResponseWriter, r *http.Request, sess *session, customer *database.Customer) {
	if h.remnawaveClient == nil {
		h.writeError(w, http.StatusServiceUnavailable, "devices_unavailable", "Устройства временно недоступны")
		return
	}

	var req deviceDeleteRequest
	if err := h.decodeJSONRequest(w, r, 4096, &req); err != nil {
		h.writeError(w, http.StatusBadRequest, "invalid_request", "Некорректный запрос")
		return
	}

	hwid := strings.TrimSpace(req.Hwid)
	if hwid == "" {
		h.writeError(w, http.StatusBadRequest, "hwid_required", "Не удалось определить устройство")
		return
	}

	userUUID := uuid.Nil
	userUUIDValid := true
	if rawUUID := strings.TrimSpace(req.UserUUID); rawUUID != "" {
		parsedUUID, parseErr := uuid.Parse(rawUUID)
		if parseErr != nil {
			userUUIDValid = false
		} else {
			userUUID = parsedUUID
		}
	}
	if !userUUIDValid || (req.UserID <= 0 && userUUID == uuid.Nil) {
		h.writeError(w, http.StatusInternalServerError, "device_delete_failed", "Не удалось удалить устройство")
		return
	}

	customer = h.syncCustomerState(r.Context(), customer)

	highestPurchase, err := h.purchaseRepository.FindHighestSuccessfulPurchaseByCustomer(r.Context(), customer.ID)
	if err != nil {
		h.writeError(w, http.StatusInternalServerError, "device_delete_failed", "Не удалось обновить подписку")
		return
	}

	panelState, err := h.remnawaveClient.GetUserStateByTelegramID(r.Context(), customer.TelegramID)
	if err != nil {
		slog.Warn("mini app: reload panel state after delete failed", "error", err, "telegramId", utils.MaskHalfInt64(customer.TelegramID))
	}

	h.writeJSON(w, http.StatusOK, map[string]any{
		"ok":   true,
		"data": h.buildSubscriptionPayload(customer, highestPurchase, panelState),
	})
}

func (h *Handler) handleDeleteDeviceExact(w http.ResponseWriter, r *http.Request, sess *session, customer *database.Customer) {
	if h.remnawaveClient == nil {
		h.writeError(w, http.StatusServiceUnavailable, "devices_unavailable", "Устройства временно недоступны")
		return
	}

	var req deviceDeleteRequest
	if err := h.decodeJSONRequest(w, r, 4096, &req); err != nil {
		h.writeError(w, http.StatusBadRequest, "invalid_request", "Некорректный запрос")
		return
	}

	hwid := strings.TrimSpace(req.Hwid)
	if hwid == "" {
		h.writeError(w, http.StatusBadRequest, "hwid_required", "Не удалось определить устройство")
		return
	}

	userUUID := uuid.Nil
	if rawUUID := strings.TrimSpace(req.UserUUID); rawUUID != "" {
		parsedUUID, parseErr := uuid.Parse(rawUUID)
		if parseErr != nil {
			h.writeError(w, http.StatusBadRequest, "invalid_user_uuid", "Не удалось определить подписку")
			return
		}
		userUUID = parsedUUID
	}
	if req.UserID <= 0 && userUUID == uuid.Nil {
		h.writeError(w, http.StatusBadRequest, "user_id_required", "Не удалось определить подписку")
		return
	}
	activeSubscription, _, err := h.loadCustomerSubscriptions(r.Context(), customer)
	if err != nil || activeSubscription == nil {
		h.writeError(w, http.StatusInternalServerError, "device_delete_failed", "Не удалось определить подписку")
		return
	}
	expectedUserID, expectedUserUUID := customerSubscriptionIdentity(activeSubscription)
	if expectedUserID <= 0 && expectedUserUUID == uuid.Nil {
		owned, lookupErr := h.panelStateForCustomerSubscription(r.Context(), customer, activeSubscription)
		if lookupErr != nil || owned == nil || (owned.UserID <= 0 && owned.UserUUID == uuid.Nil) {
			h.writeError(w, http.StatusForbidden, "device_subscription_mismatch", "Не удалось подтвердить владельца подписки")
			return
		}
		expectedUserID, expectedUserUUID = owned.UserID, owned.UserUUID
	}
	if expectedUserID > 0 && req.UserID != expectedUserID {
		h.writeError(w, http.StatusForbidden, "device_subscription_mismatch", "Устройство не относится к выбранной подписке")
		return
	}
	if expectedUserUUID != uuid.Nil && userUUID != expectedUserUUID {
		h.writeError(w, http.StatusForbidden, "device_subscription_mismatch", "Устройство не относится к выбранной подписке")
		return
	}

	// Use only the server-resolved identity, including when a client supplied an
	// extra numeric ID alongside the correct UUID of a UUID-only subscription.
	updatedDevices, err := h.remnawaveClient.DeleteUserHWIDDevice(r.Context(), expectedUserID, expectedUserUUID, hwid)
	if err != nil {
		slog.Error("mini app: exact delete device failed", "error", err, "telegramId", utils.MaskHalfInt64(customer.TelegramID), "userId", req.UserID, "userUuid", userUUID.String())
		h.writeError(w, http.StatusInternalServerError, "device_delete_failed", "Не удалось удалить устройство")
		return
	}

	highestPurchase, err := h.purchaseRepository.FindLatestSuccessfulPurchaseBySubscription(r.Context(), customer.ID, activeSubscription.ID)
	if err != nil {
		h.writeError(w, http.StatusInternalServerError, "device_delete_failed", "Не удалось обновить подписку")
		return
	}

	panelState, err := h.panelStateForCustomerSubscription(r.Context(), customer, activeSubscription)
	if err != nil {
		slog.Error("mini app: exact reload panel state after delete failed", "error", err, "telegramId", utils.MaskHalfInt64(customer.TelegramID), "userId", req.UserID, "userUuid", userUUID.String())
		h.writeError(w, http.StatusInternalServerError, "device_delete_failed", "Панель не подтвердила удаление устройства")
		return
	}
	if panelState != nil {
		panelState.Devices = updatedDevices
		panelState.UsedDevices = len(updatedDevices)
		if panelState.UserUUID == uuid.Nil {
			panelState.UserUUID = userUUID
		}
		if panelState.UserID <= 0 {
			panelState.UserID = req.UserID
		}
	}
	viewCustomer, err := h.syncCustomerSubscriptionState(r.Context(), customer, activeSubscription, panelState)
	if err != nil {
		h.writeError(w, http.StatusConflict, "subscription_state_changed", "Подписка обновилась. Повторите запрос")
		return
	}
	if panelState != nil && panelState.Exists && highestPurchase != nil && !h.purchaseMatchesPanelState(highestPurchase, panelState) {
		highestPurchase = purchaseWithEntitlements(r.Context(), h.purchaseRepository, activeSubscription.ID, highestPurchase)
	}

	h.writeJSON(w, http.StatusOK, map[string]any{
		"ok":   true,
		"data": h.buildSubscriptionPayload(viewCustomer, highestPurchase, panelState),
	})
}

func (h *Handler) handleCreateReview(w http.ResponseWriter, r *http.Request, sess *session, customer *database.Customer) {
	if h.reviewRepository == nil {
		h.writeError(w, http.StatusServiceUnavailable, "reviews_unavailable", "Отзывы временно недоступны")
		return
	}

	var req reviewCreateRequest
	if err := h.decodeJSONRequest(w, r, 8192, &req); err != nil {
		h.writeError(w, http.StatusBadRequest, "invalid_request", "Некорректный запрос")
		return
	}

	rating := req.Rating
	if rating < 1 || rating > 5 {
		h.writeError(w, http.StatusBadRequest, "invalid_rating", "Выберите оценку от 1 до 5")
		return
	}

	comment := strings.TrimSpace(req.Comment)
	if comment == "" {
		h.writeError(w, http.StatusBadRequest, "comment_required", "Напишите комментарий к отзыву")
		return
	}
	if len([]rune(comment)) > 2000 {
		h.writeError(w, http.StatusBadRequest, "comment_too_long", "Комментарий слишком длинный")
		return
	}

	existingReview, err := h.reviewRepository.FindAnyByCustomerID(r.Context(), customer.ID)
	if err != nil {
		slog.Error("mini app: review lookup failed", "error", err, "telegramId", utils.MaskHalfInt64(customer.TelegramID))
		h.writeError(w, http.StatusInternalServerError, "review_failed", "Не удалось сохранить отзыв")
		return
	}

	if existingReview != nil {
		if !existingReview.RewardGranted {
			customer = h.syncCustomerState(r.Context(), customer)
			if err := h.grantReviewReward(contextWithSessionTelegramProfile(r.Context(), sess), customer, existingReview.ID); err != nil {
				slog.Error("mini app: review reward retry failed", "error", err, "reviewId", existingReview.ID, "telegramId", utils.MaskHalfInt64(customer.TelegramID))
				h.writeError(w, http.StatusInternalServerError, "review_reward_failed", "Отзыв уже сохранён, но подарок пока не удалось выдать")
				return
			}
		}

		if updatedCustomer, findErr := h.customerRepository.FindByTelegramId(r.Context(), sess.User.ID); findErr == nil && updatedCustomer != nil {
			customer = updatedCustomer
		}

		payload, buildErr := h.buildBootstrapResponse(r.Context(), sess, customer)
		if buildErr != nil {
			h.writeError(w, http.StatusInternalServerError, "review_exists", "Отзыв уже существует")
			return
		}

		h.writeJSON(w, http.StatusOK, map[string]any{
			"ok":      true,
			"message": "Ваш отзыв уже сохранён",
			"data":    payload,
		})
		return
	}

	rewardSnapshot, err := json.Marshal(h.reviewRewards())
	if err != nil {
		h.writeError(w, http.StatusInternalServerError, "review_failed", "Не удалось сохранить отзыв")
		return
	}
	review, err := h.reviewRepository.Create(r.Context(), &database.Review{
		RewardSettings:   rewardSnapshot,
		CustomerID:       customer.ID,
		TelegramID:       customer.TelegramID,
		TelegramUsername: buildReviewUsername(sess),
		Rating:           rating,
		Comment:          comment,
	})
	if err != nil {
		if errors.Is(err, database.ErrReviewAlreadyExists) {
			h.writeError(w, http.StatusBadRequest, "review_exists", "Отзыв можно оставить только один раз")
			return
		}
		slog.Error("mini app: review create failed", "error", err, "telegramId", utils.MaskHalfInt64(customer.TelegramID))
		h.writeError(w, http.StatusInternalServerError, "review_failed", "Не удалось сохранить отзыв")
		return
	}

	h.invalidateLandingReviews()
	customer = h.syncCustomerState(r.Context(), customer)
	if err := h.grantReviewReward(contextWithSessionTelegramProfile(r.Context(), sess), customer, review.ID); err != nil {
		slog.Error("mini app: review reward failed", "error", err, "reviewId", review.ID, "telegramId", utils.MaskHalfInt64(customer.TelegramID))
		h.writeError(w, http.StatusInternalServerError, "review_reward_failed", "Отзыв сохранён, но подарок пока не удалось выдать")
		return
	}

	h.notifySupportAsync(func(ctx context.Context) {
		h.notifyAdminAboutReview(ctx, sess, review)
	})

	if updatedCustomer, findErr := h.customerRepository.FindByTelegramId(r.Context(), sess.User.ID); findErr == nil && updatedCustomer != nil {
		customer = updatedCustomer
	}

	payload, err := h.buildBootstrapResponse(r.Context(), sess, customer)
	if err != nil {
		slog.Error("mini app: rebuild bootstrap after review failed", "error", err, "reviewId", review.ID)
		h.writeError(w, http.StatusInternalServerError, "review_failed", "Отзыв сохранён, но не удалось обновить интерфейс")
		return
	}

	h.writeJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"message": reviewRewardSuccessMessage(review.RewardSettings),
		"data":    payload,
	})
}

func (h *Handler) handleAdminDeleteReview(w http.ResponseWriter, r *http.Request, sess *session, customer *database.Customer) {
	if !sess.isAdministrator() {
		h.writeError(w, http.StatusForbidden, "forbidden", "Access denied")
		return
	}
	if h.reviewRepository == nil {
		h.writeError(w, http.StatusServiceUnavailable, "reviews_unavailable", "Отзывы временно недоступны")
		return
	}

	var req reviewDeleteRequest
	if err := h.decodeJSONRequest(w, r, 2048, &req); err != nil {
		h.writeError(w, http.StatusBadRequest, "invalid_request", "Invalid request")
		return
	}
	if req.ID <= 0 {
		h.writeError(w, http.StatusBadRequest, "review_delete_failed", "Не удалось удалить отзыв")
		return
	}

	if err := h.reviewRepository.SoftDeleteByID(r.Context(), req.ID); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			h.writeError(w, http.StatusNotFound, "review_not_found", "Отзыв не найден")
			return
		}
		slog.Error("mini app: delete review", "error", err, "telegramId", utils.MaskHalfInt64(sess.User.ID), "reviewId", req.ID)
		h.writeError(w, http.StatusInternalServerError, "review_delete_failed", "Не удалось удалить отзыв")
		return
	}

	h.invalidateLandingReviews()
	payload, err := h.buildReviewsPayload(r.Context(), customer)
	if err != nil {
		slog.Error("mini app: build reviews payload after review delete", "error", err, "telegramId", utils.MaskHalfInt64(sess.User.ID), "reviewId", req.ID)
		h.writeError(w, http.StatusInternalServerError, "review_delete_failed", "Не удалось обновить отзывы")
		return
	}

	h.writeJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"message": "review_deleted",
		"data":    payload,
	})
}

func (h *Handler) handleSupportRefresh(w http.ResponseWriter, r *http.Request, sess *session, customer *database.Customer) {
	if h.supportRepository == nil {
		h.writeError(w, http.StatusServiceUnavailable, "support_unavailable", "Поддержка временно недоступна")
		return
	}

	customer = h.syncCustomerState(r.Context(), customer)
	highestPurchase, err := h.purchaseRepository.FindHighestSuccessfulPurchaseByCustomer(r.Context(), customer.ID)
	if err != nil {
		h.writeError(w, http.StatusInternalServerError, "support_refresh_failed", "Не удалось обновить обращения")
		return
	}

	payload, err := h.buildSupportPayload(r.Context(), sess, customer, highestPurchase)
	if err != nil {
		slog.Error("mini app: support refresh failed", "error", err, "telegramId", utils.MaskHalfInt64(sess.User.ID))
		h.writeError(w, http.StatusInternalServerError, "support_refresh_failed", "Не удалось обновить обращения")
		return
	}

	h.writeJSON(w, http.StatusOK, map[string]any{
		"ok":   true,
		"data": payload,
	})
}

func (h *Handler) handleSupportCreate(w http.ResponseWriter, r *http.Request, sess *session, customer *database.Customer) {
	if h.supportRepository == nil {
		h.writeError(w, http.StatusServiceUnavailable, "support_unavailable", "Поддержка временно недоступна")
		return
	}

	var req supportCreateRequest
	if err := h.decodeJSONRequest(w, r, 8192, &req); err != nil {
		h.writeError(w, http.StatusBadRequest, "invalid_request", "Некорректный запрос")
		return
	}

	subject := strings.TrimSpace(req.Subject)
	message := strings.TrimSpace(req.Message)
	if message == "" {
		h.writeError(w, http.StatusBadRequest, "message_required", "Опишите вопрос или проблему")
		return
	}
	if len([]rune(subject)) > 120 || len([]rune(message)) > 2000 {
		h.writeError(w, http.StatusBadRequest, "invalid_request", "Некорректный запрос")
		return
	}

	highestPurchase, err := h.purchaseRepository.FindHighestSuccessfulPurchaseByCustomer(r.Context(), customer.ID)
	if err != nil {
		h.writeError(w, http.StatusInternalServerError, "support_create_failed", "Не удалось создать обращение")
		return
	}
	panelUsername := h.resolveSupportPanelUsername(r.Context(), customer)

	ticket, err := h.supportRepository.CreateTicket(r.Context(), &database.SupportTicket{
		CustomerID:        customer.ID,
		Subject:           subject,
		CustomerName:      panelUsername,
		CustomerUsername:  strings.TrimPrefix(strings.TrimSpace(sess.User.Username), "@"),
		SubscriptionLabel: h.buildSubscriptionLabel(customer, highestPurchase),
	}, &database.SupportMessage{
		AuthorTelegramID: customer.TelegramID,
		Body:             message,
	})
	if err != nil {
		slog.Error("mini app: support create failed", "error", err, "telegramId", utils.MaskHalfInt64(sess.User.ID))
		h.writeError(w, http.StatusInternalServerError, "support_create_failed", "Не удалось создать обращение")
		return
	}

	h.handoffAISupportIfRequested(r.Context(), ticket.ID, message)
	createdTicket, err := h.supportRepository.FindTicketByID(r.Context(), ticket.ID)
	if err != nil || createdTicket == nil {
		h.writeError(w, http.StatusInternalServerError, "support_create_failed", "Не удалось обновить обращение")
		return
	}

	threadPayload, err := h.buildSupportThreadPayload(r.Context(), sess, customer, createdTicket)
	if err != nil {
		h.writeError(w, http.StatusInternalServerError, "support_create_failed", "Не удалось открыть обращение")
		return
	}

	h.notifySupportAsync(func(ctx context.Context) {
		h.notifyAdminAboutSupportTicket(ctx, createdTicket, message)
	})

	h.writeJSON(w, http.StatusOK, map[string]any{
		"ok":   true,
		"data": threadPayload,
	})
}

func (h *Handler) handleSupportThread(w http.ResponseWriter, r *http.Request, sess *session, customer *database.Customer) {
	if h.supportRepository == nil {
		h.writeError(w, http.StatusServiceUnavailable, "support_unavailable", "Поддержка временно недоступна")
		return
	}

	var req supportTicketRequest
	if err := h.decodeJSONRequest(w, r, 4096, &req); err != nil {
		h.writeError(w, http.StatusBadRequest, "invalid_request", "Некорректный запрос")
		return
	}

	ticket, err := h.loadSupportTicketForViewer(r.Context(), sess, customer, req.TicketID)
	if err != nil {
		slog.Error("mini app: support thread failed", "error", err, "ticketId", req.TicketID)
		h.writeError(w, http.StatusInternalServerError, "support_thread_failed", "Не удалось открыть обращение")
		return
	}
	if ticket == nil {
		h.writeError(w, http.StatusNotFound, "support_ticket_not_found", "Обращение не найдено")
		return
	}

	threadPayload, err := h.buildSupportThreadPayload(r.Context(), sess, customer, ticket)
	if err != nil {
		h.writeError(w, http.StatusInternalServerError, "support_thread_failed", "Не удалось загрузить переписку")
		return
	}

	h.writeJSON(w, http.StatusOK, map[string]any{
		"ok":   true,
		"data": threadPayload,
	})
}

func (h *Handler) handleSupportSend(w http.ResponseWriter, r *http.Request, sess *session, customer *database.Customer) {
	if h.supportRepository == nil {
		h.writeError(w, http.StatusServiceUnavailable, "support_unavailable", "Поддержка временно недоступна")
		return
	}

	var req supportSendRequest
	if err := h.decodeJSONRequest(w, r, 8192, &req); err != nil {
		h.writeError(w, http.StatusBadRequest, "invalid_request", "Некорректный запрос")
		return
	}

	body := strings.TrimSpace(req.Message)
	if body == "" {
		h.writeError(w, http.StatusBadRequest, "message_required", "Сообщение не может быть пустым")
		return
	}
	if len([]rune(body)) > 2000 {
		h.writeError(w, http.StatusBadRequest, "invalid_request", "Некорректный запрос")
		return
	}

	ticket, err := h.loadSupportTicketForViewer(r.Context(), sess, customer, req.TicketID)
	if err != nil {
		h.writeError(w, http.StatusInternalServerError, "support_send_failed", "Не удалось отправить сообщение")
		return
	}
	if ticket == nil {
		h.writeError(w, http.StatusNotFound, "support_ticket_not_found", "Обращение не найдено")
		return
	}
	if ticket.Status == database.SupportTicketStatusClosed {
		h.writeError(w, http.StatusBadRequest, "support_ticket_closed", "Обращение уже закрыто")
		return
	}

	isAdmin := sess.canAdmin("support.view")
	if isAdmin && !sess.canAdmin("support.reply") {
		h.writeError(w, http.StatusForbidden, "forbidden", "Нет права отвечать в поддержку")
		return
	}
	if isAdmin {
		if _, err := h.supportRepository.AddAdminMessage(r.Context(), ticket.ID, sess.User.ID, body); err != nil {
			slog.Error("mini app: support admin reply failed", "error", err, "ticketId", ticket.ID)
			h.writeError(w, http.StatusInternalServerError, "support_send_failed", "Не удалось отправить сообщение")
			return
		}
		h.notifySupportAsync(func(ctx context.Context) {
			h.notifyCustomerAboutSupportReply(ctx, ticket, body)
		})
	} else {
		highestPurchase, err := h.purchaseRepository.FindHighestSuccessfulPurchaseByCustomer(r.Context(), customer.ID)
		if err != nil {
			h.writeError(w, http.StatusInternalServerError, "support_send_failed", "Не удалось отправить сообщение")
			return
		}
		panelUsername := h.resolveSupportPanelUsername(r.Context(), customer)
		if _, err := h.supportRepository.AddCustomerMessage(
			r.Context(),
			ticket.ID,
			sess.User.ID,
			body,
			panelUsername,
			strings.TrimPrefix(strings.TrimSpace(sess.User.Username), "@"),
			h.buildSubscriptionLabel(customer, highestPurchase),
		); err != nil {
			slog.Error("mini app: support customer reply failed", "error", err, "ticketId", ticket.ID)
			h.writeError(w, http.StatusInternalServerError, "support_send_failed", "Не удалось отправить сообщение")
			return
		}
		h.handoffAISupportIfRequested(r.Context(), ticket.ID, body)
		h.notifySupportAsync(func(ctx context.Context) {
			h.notifyAdminAboutSupportReply(ctx, ticket, body)
		})
	}

	updatedTicket, err := h.supportRepository.FindTicketByID(r.Context(), ticket.ID)
	if err != nil || updatedTicket == nil {
		h.writeError(w, http.StatusInternalServerError, "support_send_failed", "Не удалось обновить переписку")
		return
	}

	threadPayload, err := h.buildSupportThreadPayload(r.Context(), sess, customer, updatedTicket)
	if err != nil {
		h.writeError(w, http.StatusInternalServerError, "support_send_failed", "Не удалось обновить переписку")
		return
	}

	h.writeJSON(w, http.StatusOK, map[string]any{
		"ok":   true,
		"data": threadPayload,
	})
}

func (h *Handler) handleSupportClose(w http.ResponseWriter, r *http.Request, sess *session, customer *database.Customer) {
	if h.supportRepository == nil {
		h.writeError(w, http.StatusServiceUnavailable, "support_unavailable", "Поддержка временно недоступна")
		return
	}

	if !sess.canAdmin("support.close") {
		h.writeError(w, http.StatusForbidden, "forbidden", "Недостаточно прав")
		return
	}

	var req supportTicketRequest
	if err := h.decodeJSONRequest(w, r, 4096, &req); err != nil {
		h.writeError(w, http.StatusBadRequest, "invalid_request", "Некорректный запрос")
		return
	}

	ticket, err := h.supportRepository.FindTicketByID(r.Context(), req.TicketID)
	if err != nil {
		h.writeError(w, http.StatusInternalServerError, "support_close_failed", "Не удалось закрыть обращение")
		return
	}
	if ticket == nil {
		h.writeError(w, http.StatusNotFound, "support_ticket_not_found", "Обращение не найдено")
		return
	}

	if err := h.supportRepository.CloseTicket(r.Context(), ticket.ID); err != nil {
		slog.Error("mini app: support close failed", "error", err, "ticketId", ticket.ID)
		h.writeError(w, http.StatusInternalServerError, "support_close_failed", "Не удалось закрыть обращение")
		return
	}

	updatedTicket, err := h.supportRepository.FindTicketByID(r.Context(), ticket.ID)
	if err != nil || updatedTicket == nil {
		h.writeError(w, http.StatusInternalServerError, "support_close_failed", "Не удалось обновить обращение")
		return
	}

	threadPayload, err := h.buildSupportThreadPayload(r.Context(), sess, customer, updatedTicket)
	if err != nil {
		h.writeError(w, http.StatusInternalServerError, "support_close_failed", "Не удалось обновить обращение")
		return
	}

	h.notifySupportAsync(func(ctx context.Context) {
		h.notifyCustomerAboutSupportClosed(ctx, updatedTicket)
	})

	h.writeJSON(w, http.StatusOK, map[string]any{
		"ok":   true,
		"data": threadPayload,
	})
}

func (h *Handler) handlePaymentReturnRedirect(w http.ResponseWriter, r *http.Request) {
	purchaseID, _ := strconv.ParseInt(strings.TrimSpace(r.URL.Query().Get("purchaseId")), 10, 64)
	status := "cancel"

	if purchaseID > 0 {
		// A return from the payment page is not proof of cancellation. Keep an
		// unresolved payment in the polling queue, including when YooKassa times out.
		status = string(database.PurchaseStatusPending)
		resolvedStatus, err := h.paymentService.SyncYookassaPurchaseStatus(r.Context(), purchaseID)
		if err != nil {
			slog.Warn("mini app: payment return sync failed", "error", err, "purchaseId", purchaseID)
		}
		if resolvedStatus == database.PurchaseStatusPaid || resolvedStatus == database.PurchaseStatusCancel {
			status = string(resolvedStatus)
		}
	}

	target := buildPaymentReturnTarget(purchaseID, status, r.URL.Query().Get("returnTarget"))
	http.Redirect(w, r, target, http.StatusFound)
}

func (h *Handler) buildBootstrapResponse(ctx context.Context, sess *session, customer *database.Customer) (*bootstrapResponse, error) {
	return h.buildBootstrapResponseMode(ctx, sess, customer, false)
}

func (h *Handler) loadCustomerSubscriptions(ctx context.Context, customer *database.Customer) (*database.CustomerSubscription, []database.CustomerSubscription, error) {
	if customer == nil {
		return nil, nil, errors.New("customer is required")
	}
	if h.subscriptionRepository == nil {
		fallback := &database.CustomerSubscription{
			CustomerID: customer.ID, DisplayName: "Основная", Position: 1, IsPrimary: true,
			SubscriptionLink: customer.SubscriptionLink, ExpireAt: customer.ExpireAt,
		}
		return fallback, []database.CustomerSubscription{*fallback}, nil
	}
	active, err := h.subscriptionRepository.ActiveForCustomer(ctx, customer)
	if err != nil {
		return nil, nil, err
	}
	items, err := h.subscriptionRepository.ListByCustomer(ctx, customer.ID)
	if err != nil {
		return nil, nil, err
	}
	return active, items, nil
}

func primarySubscriptionOnly(active *database.CustomerSubscription, subscriptions []database.CustomerSubscription) (*database.CustomerSubscription, []database.CustomerSubscription) {
	for _, subscription := range subscriptions {
		if subscription.IsPrimary {
			primary := subscription
			return &primary, []database.CustomerSubscription{primary}
		}
	}
	if active != nil {
		fallback := *active
		return &fallback, []database.CustomerSubscription{fallback}
	}
	if len(subscriptions) > 0 {
		fallback := subscriptions[0]
		return &fallback, []database.CustomerSubscription{fallback}
	}
	return nil, []database.CustomerSubscription{}
}

func customerSubscriptionIdentity(subscription *database.CustomerSubscription) (int64, uuid.UUID) {
	if subscription == nil {
		return 0, uuid.Nil
	}
	userID := int64(0)
	if subscription.PanelUserID != nil {
		userID = *subscription.PanelUserID
	}
	userUUID := uuid.Nil
	if subscription.PanelUserUUID != nil {
		userUUID = *subscription.PanelUserUUID
	}
	return userID, userUUID
}

func customerForActiveSubscription(customer *database.Customer, subscription *database.CustomerSubscription) *database.Customer {
	if customer == nil || subscription == nil || subscription.IsPrimary {
		return customer
	}
	copyCustomer := *customer
	copyCustomer.SubscriptionLink = subscription.SubscriptionLink
	copyCustomer.ExpireAt = subscription.ExpireAt
	return &copyCustomer
}

func (h *Handler) panelStateForCustomerSubscription(ctx context.Context, customer *database.Customer, subscription *database.CustomerSubscription) (*remnawave.UserState, error) {
	if h.remnawaveClient == nil || customer == nil || subscription == nil {
		return nil, nil
	}
	userID, userUUID := customerSubscriptionIdentity(subscription)
	if userID > 0 || userUUID != uuid.Nil {
		return h.remnawaveClient.GetUserStateByIdentity(ctx, userID, userUUID)
	}
	if subscription.IsPrimary {
		return h.remnawaveClient.GetUserStateByTelegramID(ctx, customer.TelegramID)
	}
	return nil, nil
}

var errSubscriptionObservationChanged = errors.New("subscription changed during panel refresh")

func (h *Handler) syncCustomerSubscriptionState(ctx context.Context, customer *database.Customer, subscription *database.CustomerSubscription, panelState *remnawave.UserState) (*database.Customer, error) {
	if customer == nil || subscription == nil {
		return customer, nil
	}
	userID, userUUID := customerSubscriptionIdentity(subscription)
	var link *string
	var expire *time.Time
	if panelState != nil && panelState.Exists {
		userID, userUUID = panelState.UserID, panelState.UserUUID
		// Disabled/expired subscriptions retain identity, link and actual expiry.
		// Access is decided from panel status, not by erasing this data.
		link, expire = panelState.SubscriptionLink, panelState.ExpireAt
	}
	if h.subscriptionRepository != nil {
		applied, err := h.subscriptionRepository.SyncPanelAccess(ctx, customer, subscription, userID, userUUID, link, expire)
		if err != nil {
			return customer, err
		}
		if !applied {
			return customer, errSubscriptionObservationChanged
		}
	}
	subscription.SubscriptionLink, subscription.ExpireAt = link, expire
	if userID > 0 {
		subscription.PanelUserID = &userID
	}
	if userUUID != uuid.Nil {
		subscription.PanelUserUUID = &userUUID
	}
	if subscription.IsPrimary {
		customer.SubscriptionLink, customer.ExpireAt = link, expire
		if panelState != nil && panelState.Exists && !customer.TrialUsed && h.isTrialPanelState(panelState) && h.customerRepository != nil {
			if err := h.customerRepository.UpdateFields(ctx, customer.ID, map[string]any{"trial_used": true}); err == nil {
				customer.TrialUsed = true
			}
		}
	}
	return customerForActiveSubscription(customer, subscription), nil
}

func buildSubscriptionsPayload(active *database.CustomerSubscription, subscriptions []database.CustomerSubscription) subscriptionsPayload {
	payload := subscriptionsPayload{Maximum: database.MaxCustomerSubscriptions, Items: make([]subscriptionItemPayload, 0, len(subscriptions))}
	if active != nil {
		payload.ActiveID = active.ID
	}
	now := time.Now().UTC()
	for _, subscription := range subscriptions {
		if active != nil && subscription.ID == active.ID {
			subscription = *active
		}
		status := "inactive"
		expiresAt := ""
		if subscription.ExpireAt != nil {
			expiresAt = subscription.ExpireAt.UTC().Format(time.RFC3339)
			if subscription.ExpireAt.After(now) {
				status = "active"
			}
		}
		payload.Items = append(payload.Items, subscriptionItemPayload{
			ID: subscription.ID, Name: subscription.DisplayName, Position: subscription.Position,
			IsPrimary: subscription.IsPrimary, IsActive: subscription.ID == payload.ActiveID,
			Status: status, ExpiresAt: expiresAt,
		})
	}
	return payload
}

func (h *Handler) buildBootstrapResponseMode(ctx context.Context, sess *session, customer *database.Customer, fast bool) (*bootstrapResponse, error) {
	ctx = contextWithSessionTelegramProfile(ctx, sess)
	settings := runtimeconfig.DefaultSettings()
	if h.runtimeSettings != nil {
		settings = h.runtimeSettings.Snapshot()
	}
	activeSubscription, subscriptions, err := h.loadCustomerSubscriptions(ctx, customer)
	if err != nil {
		return nil, err
	}
	if !settings.Features["additional_subscriptions"] {
		activeSubscription, subscriptions = primarySubscriptionOnly(activeSubscription, subscriptions)
	}
	viewCustomer := customerForActiveSubscription(customer, activeSubscription)

	// Panel-backed sections are independent. Start them together so a slow node
	// or squad request does not extend the subscription refresh sequentially.
	type serverLoadResult struct {
		payload serversPayload
		err     error
	}
	var serverLoad <-chan serverLoadResult
	if !fast && settings.Features["server_status"] {
		loaded := make(chan serverLoadResult, 1)
		serverLoad = loaded
		go func() {
			serverCtx, serverCancel := context.WithTimeout(ctx, 3*time.Second)
			defer serverCancel()
			payload, loadErr := h.buildServersPayload(serverCtx, sess.canAdmin("servers.view"))
			loaded <- serverLoadResult{payload: payload, err: loadErr}
		}()
	}

	type adminLoadResult struct {
		payload *adminPayload
		err     error
	}
	var adminLoad <-chan adminLoadResult
	if sess.isAdministrator() {
		loaded := make(chan adminLoadResult, 1)
		adminLoad = loaded
		go func() {
			payload, loadErr := h.buildAdminPayload(ctx)
			loaded <- adminLoadResult{payload: payload, err: loadErr}
		}()
	}

	var panelState *remnawave.UserState
	panelLookupFailed := false
	if !fast && h.remnawaveClient != nil {
		panelCtx, panelCancel := context.WithTimeout(ctx, 4*time.Second)
		panelState, err = h.panelStateForCustomerSubscription(panelCtx, customer, activeSubscription)
		panelCancel()
		if err != nil {
			panelLookupFailed = true
			slog.Warn("mini app: load panel state failed", "error", err, "telegramId", utils.MaskHalfInt64(customer.TelegramID))
		} else {
			viewCustomer, err = h.syncCustomerSubscriptionState(ctx, customer, activeSubscription, panelState)
			if err != nil {
				return nil, err
			}
		}
	}

	referralEnabled := !customer.TelegramIDIsSynthetic && settings.Features["referrals"] && (referralRewardConfigured(settings.Referrals.Trial) || referralRewardConfigured(settings.Referrals.Purchase))
	referralCount, referralTrialCount, referralPurchaseCount := 0, 0, 0
	if referralEnabled {
		count, err := h.referralRepository.CountByReferrer(ctx, customer.TelegramID)
		if err != nil {
			return nil, err
		}
		referralCount = count
		referralTrialCount, err = h.referralRepository.CountGrantedRewards(ctx, customer.TelegramID, "trial")
		if err != nil {
			return nil, err
		}
		referralPurchaseCount, err = h.referralRepository.CountGrantedRewards(ctx, customer.TelegramID, "purchase")
		if err != nil {
			return nil, err
		}
	}

	walletData, err := h.buildWalletPayload(ctx, customer, settings.Referrals)
	if err != nil {
		return nil, err
	}

	allowedMethods, err := h.availablePaymentMethods(ctx, customer)
	if err != nil {
		return nil, err
	}

	highestPurchase, err := h.purchaseRepository.FindLatestSuccessfulPurchaseBySubscription(ctx, customer.ID, activeSubscription.ID)
	if err != nil {
		return nil, err
	}
	if panelState != nil && panelState.Exists && highestPurchase != nil && !h.purchaseMatchesPanelState(highestPurchase, panelState) {
		highestPurchase = purchaseWithEntitlements(ctx, h.purchaseRepository, activeSubscription.ID, highestPurchase)
	}
	trialEligible := activeSubscription.IsPrimary && bootstrapTrialEligible(settings.Trial, viewCustomer, highestPurchase, panelState, panelLookupFailed, fast)
	linkedEmail, err := h.customerRepository.EmailForCustomer(ctx, customer.ID)
	if err != nil {
		return nil, err
	}
	if emailTrialNeedsTelegram(customer, linkedEmail) {
		trialEligible = false
	}

	supportData := supportPayload{
		IsAdmin:        sess.canAdmin("support.view"),
		OpenTickets:    []supportTicketPayload{},
		HistoryTickets: []supportTicketPayload{},
	}
	if !fast && settings.Features["support"] {
		supportData, err = h.buildSupportPayload(ctx, sess, viewCustomer, highestPurchase)
		if err != nil {
			return nil, err
		}
	}

	serverStatus := serversPayload{Items: []serverNodePayload{}}
	if serverLoad != nil {
		loaded := <-serverLoad
		serverStatus = loaded.payload
		if loaded.err != nil {
			slog.Warn("mini app: load server status failed", "error", loaded.err)
			serverStatus = serversPayload{Items: []serverNodePayload{}}
		}
	}

	reviewsData := reviewsPayload{Rewards: settings.ReviewRewards, Items: []reviewItemPayload{}}
	var reviewsErr error
	if settings.Features["reviews"] {
		reviewsData, reviewsErr = h.buildReviewsPayload(ctx, customer)
	}
	if reviewsErr != nil {
		slog.Warn("mini app: load reviews failed", "error", reviewsErr, "telegramId", utils.MaskHalfInt64(customer.TelegramID))
		reviewsData = reviewsPayload{
			Rewards:            settings.ReviewRewards,
			Count:              0,
			Average:            0,
			CanCreate:          false,
			RewardDays:         settings.ReviewRewards.Days,
			RewardTrafficBytes: int64(settings.ReviewRewards.TrafficGB) * adminUserTrafficGB,
			Items:              []reviewItemPayload{},
		}
	}

	paymentsData, err := h.buildPaymentsPayload(ctx, customer)
	if err != nil {
		slog.Warn("mini app: load payments failed", "error", err, "telegramId", utils.MaskHalfInt64(customer.TelegramID))
		paymentsData = paymentsPayload{
			Enabled: h.runtimeSettings != nil && h.runtimeSettings.FeatureEnabled("recurring_payments"),
			History: []paymentHistoryPayload{},
		}
	}
	var giftReceiptData *giftReceiptPayload
	if receipt, receiptErr := h.paymentService.LatestGiftReceipt(ctx, customer); receiptErr != nil {
		slog.Warn("mini app: load gift receipt failed", "error", receiptErr, "telegramId", utils.MaskHalfInt64(customer.TelegramID))
	} else if receipt != nil {
		giftReceiptData = &giftReceiptPayload{
			PurchaseID: receipt.PurchaseID, RecipientUsername: receipt.RecipientUsername,
			PlanLabel: receipt.PlanLabel, ShareURL: receipt.ShareURL,
			Delivered: receipt.Delivered, Message: receipt.Message,
		}
	}

	var adminData *adminPayload
	if adminLoad != nil {
		loaded := <-adminLoad
		adminData = loaded.payload
		if loaded.err != nil {
			return nil, loaded.err
		}
	}

	if !fast && panelState != nil {
		h.trackDeviceNotifications(ctx, customer, activeSubscription, panelState)
	}

	subscriptionData := h.buildSubscriptionPayload(viewCustomer, highestPurchase, panelState)
	subscriptionData.StateLoaded = !fast && !panelLookupFailed
	if panelState == nil {
		subscriptionData.UserID, _ = customerSubscriptionIdentity(activeSubscription)
		if activeSubscription.PanelUserUUID != nil {
			subscriptionData.UserUUID = activeSubscription.PanelUserUUID.String()
		}
	}
	if shouldLabelSubscriptionAsBonus(subscriptionData, highestPurchase, reviewsData.MyReview) {
		subscriptionData.IsTrial = false
		switch settings.Localization.Language {
		case "fa":
			subscriptionData.PlanLabel = "هدیه"
		case "en":
			subscriptionData.PlanLabel = "Bonus"
		default:
			subscriptionData.PlanLabel = "Бонус"
		}
	}

	referralInviteURL := buildReferralInviteURL(customer.TelegramID, referralEnabled)
	runtimeForUser := settings
	if !sess.canAdmin("interactive") {
		runtimeForUser.Interactive = runtimeconfig.InteractiveSettings{}
	}
	if !sess.canAdmin("torrents") {
		runtimeForUser.Torrents = runtimeconfig.TorrentSettings{}
	}
	if !sess.canAdmin("servers.view") {
		runtimeForUser.HiddenServerNodes = nil
	}
	return &bootstrapResponse{
		Brand: brandPayload{
			Name:    settings.Content.BrandName,
			LogoURL: settings.Content.LogoURL,
		},
		User: userPayload{
			ID:        customer.TelegramID,
			FirstName: sess.User.FirstName,
			Username:  sess.User.Username,
			PanelUsername: func() string {
				if panelState == nil {
					return ""
				}
				return strings.TrimSpace(panelState.PanelUsername)
			}(),
			PhotoURL:       sess.User.PhotoURL,
			LanguageCode:   settings.Localization.Language,
			AuthProvider:   fallbackText(sess.Provider, sessionProviderTelegram),
			Email:          linkedEmail,
			GoogleEmail:    customerGoogleEmail(customer),
			GoogleLinked:   customerGoogleSubject(customer) != "",
			TelegramLinked: !customer.TelegramIDIsSynthetic,
		},
		Subscription:  subscriptionData,
		Subscriptions: buildSubscriptionsPayload(activeSubscription, subscriptions),
		Trial: trialPayload{
			Enabled:  settings.Features["trials"] && settings.Trial.Enabled && settings.Trial.Days > 0,
			Eligible: settings.Features["trials"] && trialEligible,
			Days:     settings.Trial.Days,
		},
		Referral: referralPayload{
			Enabled:             referralEnabled,
			Count:               referralCount,
			TrialCount:          referralTrialCount,
			PurchaseCount:       referralPurchaseCount,
			BonusDays:           settings.Referrals.Purchase.Days,
			BonusTrafficBytes:   int64(settings.Referrals.Purchase.TrafficGB) * 1024 * 1024 * 1024,
			TrialReward:         settings.Referrals.Trial,
			PurchaseReward:      settings.Referrals.Purchase,
			RewardEveryPurchase: settings.Referrals.RewardEveryPurchase,
			ShareURL:            buildReferralShareURL(customer.TelegramID, referralEnabled, settings.Content.BrandName),
			InviteURL:           referralInviteURL,
		},
		Wallet:          walletData,
		Reviews:         reviewsData,
		Servers:         serverStatus,
		Support:         supportData,
		Payments:        paymentsData,
		GiftReceipt:     giftReceiptData,
		Admin:           adminData,
		Plans:           h.buildPlans(),
		PaymentMethods:  h.mapPaymentMethods(allowedMethods, settings.PaymentMethodOrder),
		PaymentChannels: publicPaymentChannels(),
		P2P:             h.buildP2PPaymentPayload(allowedMethods["p2p"]),
		Links: linksPayload{
			Support: h.runtimeLink("support", config.SupportURL()),
			Channel: h.runtimeLink("channel", config.ChannelURL()),
		},
		Meta: metaPayload{
			DaysInMonth:            config.DaysInMonth(),
			Now:                    time.Now().UTC().Format(time.RFC3339),
			BotURL:                 config.BotURL(),
			MiniAppURL:             config.GetMiniAppURL(),
			GoogleClientID:         enabledValue(settings.Features["google"], config.GoogleClientID()),
			StarsNeedPriorPurchase: config.RequirePaidPurchaseForStars(),
		},
		Runtime: runtimeForUser,
	}, nil
}

func (h *Handler) buildSubscriptionPayload(customer *database.Customer, highestPurchase *database.Purchase, panelState *remnawave.UserState) subscriptionPayload {
	payload := subscriptionPayload{Status: "inactive", Devices: []devicePayload{}, StateLoaded: panelState != nil}
	language := h.language()
	trafficPurchase := highestPurchase
	if panelState != nil && panelState.Exists && !h.purchaseMatchesPanelState(highestPurchase, panelState) {
		// Payment history describes what was bought, not a later manually changed
		// tariff. Current limits, plan and trial presentation follow the panel.
		highestPurchase = nil
	}
	resolvedPlanMonths := h.resolveSubscriptionPlanMonths(highestPurchase, panelState)
	if trafficPurchase != nil && trafficPurchase.DeviceTrafficTerms != nil {
		terms := trafficPurchase.DeviceTrafficTerms
		if terms.Enabled {
			payload.DeviceTrafficRules = append([]planbook.DeviceTrafficRule(nil), terms.Rules...)
			payload.DeviceTrafficEnforced = terms.Enforced
		}
	} else if highestPurchase != nil && highestPurchase.PlanID != nil && h.runtimeSettings != nil {
		payload.DeviceTrafficRules = subscriptionDeviceTrafficRules(h.runtimeSettings.Snapshot().Plans, *highestPurchase.PlanID)
		for _, plan := range h.runtimeSettings.Snapshot().Plans {
			if plan.ID == *highestPurchase.PlanID {
				payload.DeviceTrafficEnforced = plan.DeviceTrafficEnabled && plan.DeviceTrafficEnforced
				break
			}
		}
	}

	if panelState != nil {
		payload.UserID = panelState.UserID
		if panelState.UserUUID != uuid.Nil {
			payload.UserUUID = panelState.UserUUID.String()
		}
		payload.TrafficUsedBytes = maxInt64(panelState.UsedTrafficBytes, 0)
		payload.TrafficLimitBytes = maxInt64(panelState.TrafficLimitBytes, 0)
		payload.DeviceUsedCount = maxInt(panelState.UsedDevices, 0)
		payload.DeviceLimitCount = maxInt(panelState.DeviceLimit, 0)
		payload.Devices = buildDevicePayloads(panelState.Devices)
		payload.DevicesLoaded = panelState.DevicesLoaded
		payload.DeviceManagement = panelState.DeviceTrafficManaged
		payload.DeviceTrafficUserManaged = panelState.DeviceTrafficUserManaged
		payload.BlockedDevices = buildDevicePayloads(panelState.BlockedDevices)
	}
	if customer.ExpireAt != nil {
		payload.ExpiresAt = customer.ExpireAt.UTC().Format(time.RFC3339)
	}
	if customer.ExpireAt == nil || !customer.ExpireAt.After(time.Now()) || (panelState != nil && !panelState.Active) {
		return payload
	}

	payload.Status = "active"
	payload.DaysLeft = daysLeft(*customer.ExpireAt)
	payload.ExpiresAt = customer.ExpireAt.UTC().Format(time.RFC3339)
	if highestPurchase != nil && highestPurchase.Days > 0 {
		payload.PlanDays = highestPurchase.Days
		payload.PlanLabel = planLabelForPurchase(highestPurchase, 0, language)
	} else if resolvedPlanMonths > 0 {
		payload.PlanMonths = resolvedPlanMonths
		payload.PlanLabel = planLabelForPurchase(highestPurchase, resolvedPlanMonths, language)
	} else if h.isTrialSubscription(customer, panelState) {
		payload.IsTrial = true
	}
	payload.HasAccessLink = customer.SubscriptionLink != nil && strings.TrimSpace(*customer.SubscriptionLink) != ""
	if payload.HasAccessLink {
		payload.SubscriptionLink = *customer.SubscriptionLink
	}
	if panelState != nil && panelState.SubscriptionLink != nil {
		payload.SubscriptionLink = *panelState.SubscriptionLink
		payload.HasAccessLink = strings.TrimSpace(payload.SubscriptionLink) != ""
	}
	fallbackTrafficLimit := int64(config.TrafficLimit())
	fallbackDeviceLimit := config.DeviceLimitForMonths(1)
	if payload.IsTrial {
		trial := h.trialSettings()
		fallbackTrafficLimit = trialTrafficLimitBytes(trial)
		fallbackDeviceLimit = trial.DeviceLimit
	} else if highestPurchase != nil && highestPurchase.TrafficLimitBytes != nil {
		fallbackTrafficLimit = *highestPurchase.TrafficLimitBytes
		if highestPurchase.DeviceLimitCount != nil {
			fallbackDeviceLimit = *highestPurchase.DeviceLimitCount
		}
	} else if resolvedPlanMonths > 0 {
		if plan, ok := h.checkoutPlanForRequest("", resolvedPlanMonths); ok {
			fallbackTrafficLimit = plan.TrafficLimitBytes
			fallbackDeviceLimit = plan.DeviceLimitCount
		} else {
			fallbackTrafficLimit = int64(config.TrafficLimitForMonths(resolvedPlanMonths))
			fallbackDeviceLimit = config.DeviceLimitForMonths(resolvedPlanMonths)
		}
	}
	if panelState == nil {
		payload.TrafficLimitBytes = maxInt64(fallbackTrafficLimit, 0)
	} else if payload.TrafficLimitBytes < 0 {
		payload.TrafficLimitBytes = maxInt64(fallbackTrafficLimit, 0)
	}
	if panelState == nil {
		payload.DeviceLimitCount = maxInt(fallbackDeviceLimit, 0)
	} else if payload.DeviceLimitCount < 0 {
		payload.DeviceLimitCount = maxInt(fallbackDeviceLimit, 0)
	}

	return payload
}

// Compatibility wrappers keep the pure helpers available for existing tests and
// callers that intentionally use legacy defaults without a runtime service.
func buildSubscriptionPayload(customer *database.Customer, highestPurchase *database.Purchase, panelState *remnawave.UserState) subscriptionPayload {
	return (&Handler{}).buildSubscriptionPayload(customer, highestPurchase, panelState)
}

func shouldLabelSubscriptionAsBonus(payload subscriptionPayload, highestPurchase *database.Purchase, review *reviewItemPayload) bool {
	return payload.Status == "active" && payload.PlanMonths <= 0 && highestPurchase == nil && review != nil && review.RewardGranted
}

func (h *Handler) resolveSubscriptionPlanMonths(highestPurchase *database.Purchase, panelState *remnawave.UserState) int {
	if highestPurchase != nil && highestPurchase.Month > 0 && (panelState == nil || !panelState.Exists || h.purchaseMatchesPanelState(highestPurchase, panelState)) {
		return highestPurchase.Month
	}

	return h.inferPlanMonthsFromPanelState(panelState)
}

func (h *Handler) purchaseMatchesPanelState(purchase *database.Purchase, state *remnawave.UserState) bool {
	if purchase == nil || state == nil || !state.Exists {
		return false
	}
	traffic, devices := int64(-1), -1
	if plan, ok := h.checkoutPlanForRequest("", purchase.Month); purchase.Month > 0 && ok {
		traffic, devices = plan.TrafficLimitBytes, plan.DeviceLimitCount
	}
	if purchase.TrafficLimitBytes != nil {
		traffic = *purchase.TrafficLimitBytes
	}
	if purchase.DeviceLimitCount != nil {
		devices = *purchase.DeviceLimitCount
	}
	return (traffic < 0 || traffic == state.TrafficLimitBytes) && (devices < 0 || state.DeviceLimit < 0 || devices == state.DeviceLimit)
}

func resolveSubscriptionPlanMonths(highestPurchase *database.Purchase, panelState *remnawave.UserState) int {
	return (&Handler{}).resolveSubscriptionPlanMonths(highestPurchase, panelState)
}

func (h *Handler) inferPlanMonthsFromPanelState(panelState *remnawave.UserState) int {
	if panelState == nil || !panelState.Exists {
		return 0
	}

	trafficLimitBytes := maxInt64(panelState.TrafficLimitBytes, 0)
	deviceLimit := panelState.DeviceLimit

	for _, plan := range h.checkoutPlans() {
		if trafficLimitBytes == plan.TrafficLimitBytes && deviceLimit == plan.DeviceLimitCount {
			return plan.Months
		}
	}

	return 0
}

func (h *Handler) isTrialPanelState(panelState *remnawave.UserState) bool {
	if panelState == nil || !panelState.Exists {
		return false
	}

	trial := h.trialSettings()
	return maxInt64(panelState.TrafficLimitBytes, 0) == trialTrafficLimitBytes(trial) &&
		maxInt(panelState.DeviceLimit, 0) == trial.DeviceLimit
}

func (h *Handler) isTrialSubscription(customer *database.Customer, panelState *remnawave.UserState) bool {
	if panelState != nil && panelState.Exists {
		return h.isTrialPanelState(panelState)
	}

	return customer != nil && customer.TrialUsed
}

func buildDevicePayloads(devices []remnawave.UserDevice) []devicePayload {
	if len(devices) == 0 {
		return []devicePayload{}
	}

	payload := make([]devicePayload, 0, len(devices))
	for _, device := range devices {
		payload = append(payload, devicePayload{
			Paused: device.Paused, Blocked: device.Blocked, BlockedAt: formatOptionalTime(device.BlockedAt), CanSetTrafficLimit: device.CanSetTrafficLimit,
			TrafficUsedBytes:  device.TrafficUsedBytes,
			TrafficLimitBytes: device.TrafficLimitBytes,
			Slot:              device.Slot,
			Hwid:              strings.TrimSpace(device.Hwid),
			Platform:          strings.TrimSpace(device.Platform),
			OSVersion:         strings.TrimSpace(device.OSVersion),
			DeviceModel:       strings.TrimSpace(device.DeviceModel),
			UserAgent:         strings.TrimSpace(device.UserAgent),
			CreatedAt:         formatOptionalTime(device.CreatedAt),
			UpdatedAt:         formatOptionalTime(device.UpdatedAt),
		})
	}

	return payload
}

func (h *Handler) syncCustomerState(ctx context.Context, customer *database.Customer) *database.Customer {
	if h.remnawaveClient == nil || customer == nil {
		return customer
	}
	if h.subscriptionRepository != nil {
		subscription, err := h.subscriptionRepository.EnsurePrimary(ctx, customer)
		if err != nil {
			return customer
		}
		panelCtx, cancel := context.WithTimeout(ctx, 4*time.Second)
		defer cancel()
		panelState, err := h.panelStateForCustomerSubscription(panelCtx, customer, subscription)
		if err != nil {
			return customer
		}
		updated, err := h.syncCustomerSubscriptionState(ctx, customer, subscription, panelState)
		if err != nil {
			return customer
		}
		return updated
	}
	panelState, err := h.remnawaveClient.GetUserStateByTelegramID(ctx, customer.TelegramID)
	if err != nil {
		return customer
	}
	return h.syncCustomerStateFromPanelState(ctx, customer, panelState)
}

func (h *Handler) syncCustomerStateFromPanelState(ctx context.Context, customer *database.Customer, panelState *remnawave.UserState) *database.Customer {
	if customer == nil {
		return customer
	}

	updates := map[string]any{}
	if panelState != nil && panelState.Exists && !customer.TrialUsed && h.isTrialPanelState(panelState) {
		updates["trial_used"] = true
	}
	if panelState == nil || !panelState.Exists {
		if customer.ExpireAt != nil {
			updates["expire_at"] = nil
		}
		if customer.SubscriptionLink != nil {
			updates["subscription_link"] = nil
		}
	} else {
		if !timePtrEqual(customer.ExpireAt, panelState.ExpireAt) {
			updates["expire_at"] = panelState.ExpireAt
		}
		if !stringPtrEqual(customer.SubscriptionLink, panelState.SubscriptionLink) {
			updates["subscription_link"] = panelState.SubscriptionLink
		}
	}

	if len(updates) == 0 {
		return customer
	}

	if err := h.customerRepository.UpdateFields(ctx, customer.ID, updates); err != nil {
		slog.Warn("mini app: failed to persist synced customer state", "error", err, "telegramId", utils.MaskHalfInt64(customer.TelegramID))
		return customer
	}

	if value, ok := updates["expire_at"]; ok {
		if value == nil {
			customer.ExpireAt = nil
		} else if expireAt, ok := value.(*time.Time); ok {
			customer.ExpireAt = expireAt
		}
	}

	if value, ok := updates["subscription_link"]; ok {
		if value == nil {
			customer.SubscriptionLink = nil
		} else if link, ok := value.(*string); ok {
			customer.SubscriptionLink = link
		}
	}
	if value, ok := updates["trial_used"]; ok {
		if trialUsed, ok := value.(bool); ok {
			customer.TrialUsed = trialUsed
		}
	}

	return customer
}

func bootstrapTrialEligible(trial runtimeconfig.TrialSettings, customer *database.Customer, highestPurchase *database.Purchase, panelState *remnawave.UserState, panelLookupFailed, fast bool) bool {
	if !trial.Enabled || trial.Days == 0 || customer == nil || customer.TrialUsed || highestPurchase != nil {
		return false
	}
	if customer.ExpireAt != nil && customer.ExpireAt.After(time.Now()) {
		return false
	}
	if !fast && panelLookupFailed {
		return false
	}
	return fast || panelState == nil || !panelState.Exists
}

func (h *Handler) canActivateTrial(ctx context.Context, customer *database.Customer) (bool, error) {
	trial := runtimeconfig.DefaultSettings().Trial
	if h.runtimeSettings != nil {
		trial = h.runtimeSettings.TrialSettings()
	}
	if !trial.Enabled || trial.Days == 0 || customer == nil || customer.TrialUsed {
		return false, nil
	}

	if customer.ExpireAt != nil && customer.ExpireAt.After(time.Now()) {
		return false, nil
	}

	purchase, err := h.purchaseRepository.FindSuccessfulPurchaseByCustomer(ctx, customer.ID)
	if err != nil {
		return false, err
	}

	if h.remnawaveClient != nil {
		panelState, err := h.remnawaveClient.GetUserStateByTelegramID(ctx, customer.TelegramID)
		if err != nil {
			return false, err
		}
		if panelState != nil && panelState.Exists {
			return false, nil
		}
	}

	return purchase == nil, nil
}

func serverNodeID(node remnawave.NodeStatus) string {
	if value := strings.ToLower(strings.TrimSpace(node.UUID)); value != "" {
		return "uuid:" + value
	}
	if value := strings.ToLower(strings.TrimSpace(node.Address)); value != "" {
		return "address:" + value + "|" + strings.ToLower(strings.TrimSpace(node.Name))
	}
	return "name:" + strings.ToLower(strings.TrimSpace(node.Name))
}

func (h *Handler) buildServersPayload(ctx context.Context, includeHidden bool) (serversPayload, error) {
	if h.remnawaveClient == nil {
		return serversPayload{Items: []serverNodePayload{}}, nil
	}

	nodes, err := h.remnawaveClient.GetNodesStatus(ctx)
	if err != nil {
		return serversPayload{}, err
	}

	var hiddenIDs []string
	if h.runtimeSettings != nil {
		hiddenIDs = h.runtimeSettings.Snapshot().HiddenServerNodes
	}
	return filterServerNodes(nodes, hiddenIDs, includeHidden), nil
}

func filterServerNodes(nodes []remnawave.NodeStatus, hiddenNodeIDs []string, includeHidden bool) serversPayload {
	items := make([]serverNodePayload, 0, len(nodes))
	hiddenIDs := make(map[string]struct{}, len(hiddenNodeIDs))
	for _, id := range hiddenNodeIDs {
		hiddenIDs[id] = struct{}{}
	}
	for _, node := range nodes {
		id := serverNodeID(node)
		_, hidden := hiddenIDs[id]
		if hidden && !includeHidden {
			continue
		}
		item := serverNodePayload{
			Name:        node.Name,
			Address:     node.Address,
			CountryCode: node.CountryCode,
			Online:      node.IsOnline,
		}
		if includeHidden {
			item.ID = id
			item.Hidden = hidden
		}
		items = append(items, item)
	}

	return serversPayload{Items: items}
}

func (h *Handler) buildReviewsPayload(ctx context.Context, customer *database.Customer) (reviewsPayload, error) {
	rewards := h.reviewRewards()
	result := reviewsPayload{
		Rewards:            rewards,
		Count:              0,
		Average:            0,
		CanCreate:          true,
		RewardDays:         rewards.Days,
		RewardTrafficBytes: int64(rewards.TrafficGB) * adminUserTrafficGB,
		Items:              []reviewItemPayload{},
	}
	if h.reviewRepository == nil || customer == nil {
		return result, nil
	}

	summary, err := h.reviewRepository.GetSummary(ctx)
	if err != nil {
		return result, err
	}
	if summary != nil {
		result.Count = maxInt(summary.Count, 0)
		result.Average = roundRating(summary.Average)
	}

	items, err := h.reviewRepository.ListLatest(ctx, reviewListLimit)
	if err != nil {
		return result, err
	}

	payload := make([]reviewItemPayload, 0, len(items))
	for _, item := range items {
		mapped := reviewItemPayload{
			ID:            item.ID,
			Username:      strings.TrimSpace(item.TelegramUsername),
			Rating:        item.Rating,
			Comment:       strings.TrimSpace(item.Comment),
			CreatedAt:     formatOptionalTime(item.CreatedAt),
			RewardGranted: item.RewardGranted,
			IsMine:        item.CustomerID == customer.ID,
		}
		if mapped.Username == "" {
			mapped.Username = "user"
		}
		payload = append(payload, mapped)
		if mapped.IsMine {
			itemCopy := mapped
			result.MyReview = &itemCopy
			result.CanCreate = false
		}
	}
	result.Items = payload

	if result.MyReview == nil {
		myReview, err := h.reviewRepository.FindAnyByCustomerID(ctx, customer.ID)
		if err != nil {
			return result, err
		}
		if myReview != nil {
			result.CanCreate = false
			result.MyReview = &reviewItemPayload{
				ID:            myReview.ID,
				Username:      strings.TrimSpace(myReview.TelegramUsername),
				Rating:        myReview.Rating,
				Comment:       strings.TrimSpace(myReview.Comment),
				CreatedAt:     formatOptionalTime(myReview.CreatedAt),
				RewardGranted: myReview.RewardGranted,
				IsMine:        true,
			}
		}
	}

	if result.MyReview != nil && h.promoCodeRepository != nil {
		promo, err := h.promoCodeRepository.FindReviewPromo(ctx, result.MyReview.ID, customer.ID)
		if err != nil {
			return result, err
		}
		if promo != nil {
			result.MyReview.RewardPromoCode = promo.Code
			result.MyReview.RewardPromoStatus = promoStatus(promo, time.Now().UTC())
			if promo.ExpiresAt != nil {
				result.MyReview.RewardPromoExpiresAt = formatOptionalTime(*promo.ExpiresAt)
			}
		}
	}
	return result, nil
}

func (h *Handler) buildPaymentsPayload(ctx context.Context, customer *database.Customer) (paymentsPayload, error) {
	result := paymentsPayload{
		Enabled: h.runtimeSettings != nil && h.runtimeSettings.FeatureEnabled("recurring_payments"),
		History: []paymentHistoryPayload{},
	}
	if customer == nil {
		return result, nil
	}
	language := h.language()

	method, err := h.customerRepository.FindRecurringMethod(ctx, customer.ID)
	if err != nil {
		return result, err
	}
	realPaymentMethod := method != nil
	result.HasPaymentMethod = realPaymentMethod
	result.AutoPaymentEnabled = realPaymentMethod && method.Enabled
	if method == nil {
		active, err := h.customerRepository.ListActiveRecurringSubscriptions(ctx, customer.ID)
		if err != nil {
			return result, err
		}
		if len(active) > 0 {
			pending := active[0]
			result.HasPaymentMethod = true
			result.AutoPaymentEnabled = true
			result.AutoPaymentPlanMonths = pending.Months
			result.Method = &savedPaymentMethodPayload{Title: "Ожидает подтверждения · " + pending.Provider, Provider: pending.Provider, Pending: true}
		}
	}

	latestYookasaPurchase, err := h.purchaseRepository.FindLatestSuccessfulYookasaPurchaseByCustomer(ctx, customer.ID)
	if err != nil {
		return result, err
	}

	if method != nil {
		result.AutoPaymentPlanMonths = method.Months
	} else if result.AutoPaymentPlanMonths == 0 && customer.AutoPaymentPlanMonths != nil && *customer.AutoPaymentPlanMonths > 0 {
		result.AutoPaymentPlanMonths = *customer.AutoPaymentPlanMonths
	} else if result.AutoPaymentPlanMonths == 0 && latestYookasaPurchase != nil && latestYookasaPurchase.Month > 0 {
		result.AutoPaymentPlanMonths = latestYookasaPurchase.Month
	}

	if realPaymentMethod {
		methodTitle := strings.TrimSpace(method.Title)
		if methodTitle == "" && latestYookasaPurchase != nil {
			methodTitle = paymentMethodTitleForPurchase(latestYookasaPurchase, language)
		}
		if methodTitle == "" {
			methodTitle = paymentMethodFallbackTitle(database.InvoiceTypeYookasa, language)
		}

		result.Method = &savedPaymentMethodPayload{
			Title:    methodTitle,
			Provider: method.Provider,
			Type:     strings.TrimSpace(valueOrEmpty(customer.YookasaPaymentMethodType)),
			SavedAt:  formatOptionalTime(method.SavedAt),
		}
	} else if result.Method == nil && config.PaymentMethodDemoEnabled() {
		methodTitle := strings.TrimSpace(config.PaymentMethodDemoTitle())
		if methodTitle == "" {
			methodTitle = paymentMethodFallbackTitle(database.InvoiceTypeYookasa, language)
		}
		result.HasPaymentMethod = true
		result.Method = &savedPaymentMethodPayload{
			Title: methodTitle,
			Type:  strings.TrimSpace(config.PaymentMethodDemoType()),
			Demo:  true,
		}
	}

	purchases, err := h.purchaseRepository.ListByCustomer(ctx, customer.ID, 30)
	if err != nil {
		return result, err
	}

	history := make([]paymentHistoryPayload, 0, len(purchases))
	for _, purchase := range purchases {
		history = append(history, paymentHistoryPayload{
			ID:                 purchase.ID,
			Months:             purchase.Month,
			Days:               purchase.Days,
			PlanLabel:          planLabelForPurchase(&purchase, purchase.Month, language),
			Amount:             purchase.Amount,
			Currency:           strings.TrimSpace(purchase.Currency),
			Status:             string(purchase.Status),
			InvoiceType:        string(purchase.InvoiceType),
			PaymentMethodTitle: paymentMethodTitleForPurchase(&purchase, language),
			IsAutoPayment:      purchase.IsAutoPayment,
			CreatedAt:          formatOptionalTime(purchase.CreatedAt),
			PaidAt:             formatOptionalTime(timeOrNil(purchase.PaidAt)),
		})
	}
	result.History = history

	return result, nil
}

func (h *Handler) buildWalletPayload(ctx context.Context, customer *database.Customer, settings runtimeconfig.ReferralSettings) (walletPayload, error) {
	result := walletPayload{
		Currency:               "RUB",
		PaymentsEnabled:        settings.BalancePaymentsEnabled,
		WithdrawalsEnabled:     settings.WithdrawalsEnabled,
		MinimumWithdrawalCents: int64(settings.MinimumWithdrawalRub) * 100,
		Transactions:           []database.BalanceTransaction{},
		Withdrawals:            []database.BalanceWithdrawal{},
	}
	if h.walletRepository == nil || customer == nil {
		return result, nil
	}
	var err error
	result.BalanceCents, err = h.walletRepository.Balance(ctx, customer.ID)
	if err != nil {
		return result, err
	}
	result.Transactions, err = h.walletRepository.ListTransactions(ctx, customer.ID, 30)
	if err != nil {
		return result, err
	}
	result.Withdrawals, err = h.walletRepository.ListWithdrawalsByCustomer(ctx, customer.ID, 20)
	return result, err
}

func (h *Handler) buildAdminPayload(ctx context.Context) (*adminPayload, error) {
	access := accessFromContext(ctx)
	payload := &adminPayload{
		Access:       access,
		PromoCodes:   []promoCodePayload{},
		Settings:     runtimeconfig.DefaultSettings(),
		Events:       []database.OperationalEvent{},
		Integrations: []integrations.ProviderView{},
		Squads:       remnawave.SquadCatalog{Internal: []remnawave.SquadOption{}, External: []remnawave.SquadOption{}},
		Withdrawals:  []database.BalanceWithdrawal{},
	}
	if h.walletRepository != nil && access.can("wallet.withdrawals") {
		withdrawals, err := h.walletRepository.ListPendingWithdrawals(ctx, 100)
		if err != nil {
			return nil, err
		}
		payload.Withdrawals = withdrawals
	}
	if h.integrationSettings != nil {
		for _, view := range h.integrationSettings.ListAdmin() {
			if access.can(adminIntegrationPermission(view.ID)) {
				payload.Integrations = append(payload.Integrations, view)
			}
		}
	}
	if h.runtimeSettings != nil {
		payload.Settings = h.runtimeSettings.Snapshot()
	}
	payload.Settings = adminSettingsForAccess(payload.Settings, access)
	if h.remnawaveClient != nil && (access.can("plans") || access.can("trial")) {
		squadCtx, squadCancel := context.WithTimeout(ctx, 2*time.Second)
		defer squadCancel()
		squads, err := h.remnawaveClient.ListSquads(squadCtx)
		payload.Squads = squads
		if err != nil {
			slog.Warn("mini app: load squads for admin failed", "error", err)
		}
	}
	if h.errorReporter != nil && access.can("diagnostics") {
		events, err := h.errorReporter.List(ctx, 60, false)
		if err != nil {
			return nil, err
		}
		payload.Events = events
	}

	if h.promoCodeRepository != nil && access.can("promocodes") {
		items, err := h.promoCodeRepository.ListLatest(ctx, 40)
		if err != nil {
			return nil, err
		}
		payload.PromoCodes = make([]promoCodePayload, 0, len(items))
		now := time.Now().UTC()
		for _, item := range items {
			status := promoStatus(&item, now)
			if item.MaxRedemptions != nil {
				reserved, err := h.purchaseRepository.CountActivePromoReservations(ctx, item.ID)
				if err != nil {
					return nil, err
				}
				if item.RedemptionCount+reserved >= *item.MaxRedemptions {
					status = "exhausted"
				}
			}
			payload.PromoCodes = append(payload.PromoCodes, promoCodePayload{
				IsPersonal:      item.OwnerCustomerID != nil,
				IsActive:        item.IsActive,
				UpdatedAt:       item.UpdatedAt.UTC().Format(time.RFC3339Nano),
				ID:              item.ID,
				Code:            item.Code,
				DiscountPercent: item.DiscountPercent,
				RewardType:      item.RewardType,
				RewardValue:     item.RewardValue,
				RewardTrafficGB: item.RewardTrafficGB,
				ExpiresAt:       formatOptionalTime(timeOrNil(item.ExpiresAt)),
				MaxRedemptions:  optionalIntValue(item.MaxRedemptions),
				RedemptionCount: item.RedemptionCount,
				Status:          status,
				CreatedAt:       item.CreatedAt.UTC().Format(time.RFC3339),
			})
		}
	}

	return payload, nil
}

type checkoutPlan = planbook.CheckoutPlan

func (h *Handler) trialSettings() runtimeconfig.TrialSettings {
	if h.runtimeSettings != nil {
		return h.runtimeSettings.TrialSettings()
	}
	return runtimeconfig.DefaultSettings().Trial
}

func trialTrafficLimitBytes(trial runtimeconfig.TrialSettings) int64 {
	if trial.UnlimitedTraffic || trial.TrafficGB <= 0 {
		return 0
	}
	return int64(trial.TrafficGB) * 1024 * 1024 * 1024
}

func (h *Handler) checkoutPlans() []checkoutPlan {
	if h.runtimeSettings != nil {
		return h.runtimeSettings.CheckoutPlans()
	}
	return planbook.All()
}

func (h *Handler) checkoutPlanForRequest(planID string, months int) (checkoutPlan, bool) {
	if h.runtimeSettings != nil {
		return h.runtimeSettings.CheckoutPlan(planID, months)
	}
	return planbook.ForIDOrMonths(planID, months)
}

func (h *Handler) devicePackForRequest(packID string) (runtimeconfig.DevicePackSettings, bool) {
	packID = strings.TrimSpace(packID)
	if packID == "" || h.runtimeSettings == nil {
		return runtimeconfig.DevicePackSettings{}, false
	}
	for _, pack := range h.runtimeSettings.Snapshot().DevicePacks {
		if pack.Enabled && pack.ID == packID {
			return pack, true
		}
	}
	return runtimeconfig.DevicePackSettings{}, false
}

func (h *Handler) trafficPackForRequest(packID string) (runtimeconfig.TrafficPackSettings, bool) {
	packID = strings.TrimSpace(packID)
	if packID == "" || h.runtimeSettings == nil {
		return runtimeconfig.TrafficPackSettings{}, false
	}
	for _, pack := range h.runtimeSettings.Snapshot().TrafficPacks {
		if pack.Enabled && pack.ID == packID {
			return pack, true
		}
	}
	return runtimeconfig.TrafficPackSettings{}, false
}

func devicePackPlanEnd(start time.Time, plan checkoutPlan, daysInMonth int) time.Time {
	days := plan.Days
	if days <= 0 {
		days = plan.Months * daysInMonth
	}
	return start.Add(time.Duration(days) * 24 * time.Hour)
}

func checkoutDevicePrice(pack runtimeconfig.DevicePackSettings, invoiceType database.InvoiceType, expiry *time.Time, now time.Time) int {
	if expiry == nil || pack.Devices <= 0 {
		return 0
	}
	monthly := pack.PriceRub
	if invoiceType == database.InvoiceTypeTelegram {
		monthly = pack.PriceStars
	}
	return payment.DevicePackAmount(monthly, expiry.Sub(now))
}

func checkoutAmountForPlan(plan checkoutPlan, invoiceType database.InvoiceType) (int, bool) {
	return planbook.AmountForInvoice(plan, invoiceType)
}

func (h *Handler) resolvePromoCode(ctx context.Context, customerID int64, rawCode string) (*database.PromoCode, string, string, error) {
	if h.promoCodeRepository == nil {
		return nil, "", "promo_unavailable", nil
	}

	code := database.NormalizePromoCode(rawCode)
	if code == "" {
		return nil, "", "promo_code_required", nil
	}
	if !database.IsValidPromoCode(code) {
		return nil, "", "promo_invalid_format", nil
	}

	promo, err := h.promoCodeRepository.FindByCode(ctx, code)
	if err != nil {
		return nil, "", "", err
	}
	if promo == nil {
		return nil, code, "promo_not_found", nil
	}
	if !promo.AvailableToCustomer(customerID) {
		return nil, code, "promo_not_found", nil
	}
	if customerID > 0 && promo.RewardType != "discount" {
		redemption, err := h.promoCodeRepository.FindRewardRedemption(ctx, promo.ID, customerID)
		if err != nil {
			return nil, "", "", err
		}
		if redemption != nil && redemption.Status == "pending" {
			return promo, code, "", nil
		}
	}
	if !promo.IsActive {
		return nil, code, "promo_inactive", nil
	}
	if promo.ExpiresAt != nil && !promo.ExpiresAt.After(time.Now().UTC()) {
		return nil, code, "promo_expired", nil
	}
	if customerID > 0 {
		used, err := h.promoCodeRepository.HasCustomerRedemption(ctx, promo.ID, customerID)
		if err != nil {
			return nil, "", "", err
		}
		if used {
			return nil, code, "promo_already_used", nil
		}
		pending, err := h.purchaseRepository.HasPendingPromoPurchaseByCustomer(ctx, customerID, promo.ID)
		if err != nil {
			return nil, "", "", err
		}
		if pending {
			return nil, code, "promo_pending", nil
		}
	}
	if promo.MaxRedemptions != nil {
		reserved, err := h.purchaseRepository.CountActivePromoReservations(ctx, promo.ID)
		if err != nil {
			return nil, "", "", err
		}
		if promo.RedemptionCount+reserved >= *promo.MaxRedemptions {
			return nil, code, "promo_limit_reached", nil
		}
	}

	return promo, code, "", nil
}

func promoStatus(promo *database.PromoCode, now time.Time) string {
	if promo == nil {
		return "inactive"
	}
	if !promo.IsActive {
		return "inactive"
	}
	if promo.ExpiresAt != nil && !promo.ExpiresAt.After(now) {
		return "expired"
	}
	if promo.MaxRedemptions != nil && promo.RedemptionCount >= *promo.MaxRedemptions {
		return "exhausted"
	}
	return "active"
}

func parsePromoExpiry(value string) (*time.Time, error) {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return nil, nil
	}

	layouts := []string{
		time.RFC3339,
		"2006-01-02T15:04",
		"2006-01-02",
	}
	for _, layout := range layouts {
		if parsed, err := time.Parse(layout, trimmed); err == nil {
			utc := parsed.UTC()
			return &utc, nil
		}
	}

	return nil, fmt.Errorf("invalid promo expiry: %s", trimmed)
}

func applyDiscount(amount int, discountPercent int) int {
	if amount <= 0 {
		return 0
	}
	if discountPercent <= 0 {
		return amount
	}

	discounted := int(math.Round(float64(amount) * float64(100-discountPercent) / 100))
	if discounted < 1 {
		return 1
	}
	return discounted
}

func promoErrorMessage(code string) string {
	switch code {
	case "promo_code_required":
		return "Promo code is required"
	case "promo_invalid_format":
		return "Promo code format is invalid"
	case "promo_not_found":
		return "Promo code was not found"
	case "promo_expired":
		return "Promo code has expired"
	case "promo_inactive":
		return "Promo code is inactive"
	case "promo_limit_reached":
		return "Promo code limit reached"
	case "promo_already_used":
		return "Promo code already used"
	case "promo_pending":
		return "Promo code is already attached to a pending purchase"
	case "promo_invalid_discount":
		return "Discount percent is invalid"
	case "promo_invalid_reward":
		return "Promo reward is invalid"
	case "promo_reward_requires_activation":
		return "Activate this reward separately from checkout"
	case "promo_discount_checkout_only":
		return "Discount codes are applied at checkout"
	case "promo_subscription_unavailable":
		return "Select an existing subscription before activating this reward"
	case "promo_traffic_unlimited":
		return "This subscription already has unlimited traffic"
	case "promo_wallet_unavailable":
		return "Balance is temporarily unavailable"
	case "promo_reward_failed":
		return "Reward could not be activated. Please try again"
	case "promo_pending_reward":
		return "A reward is still being activated. Try deleting the code later"
	case "promo_invalid_expiry":
		return "Promo expiry date is invalid"
	case "promo_invalid_limit":
		return "Promo usage limit is invalid"
	case "promo_already_exists":
		return "Promo code already exists"
	case "promo_create_failed":
		return "Failed to create promo code"
	case "promo_delete_failed":
		return "Failed to delete promo code"
	case "promo_unavailable":
		return "Promo codes are temporarily unavailable"
	default:
		return "Promo code is unavailable"
	}
}

func optionalIntValue(value *int) int {
	if value == nil {
		return 0
	}
	return *value
}

func promoCodeIDOrNil(promo *database.PromoCode) *int64 {
	if promo == nil || promo.ID == 0 {
		return nil
	}
	id := promo.ID
	return &id
}

func promoDiscountPercentOrZero(promo *database.PromoCode) int {
	if promo == nil {
		return 0
	}
	return promo.DiscountPercent
}

func planLabelForMonths(months int, language string) string {
	isEnglish := strings.HasPrefix(strings.ToLower(strings.TrimSpace(language)), "en")
	switch months {
	case 1:
		if isEnglish {
			return "1 month"
		}
		return "Месяц"
	case 3:
		if isEnglish {
			return "3 months"
		}
		return "3 Месяца"
	case 6:
		if isEnglish {
			return "6 months"
		}
		return "6 Месяцев"
	case 12:
		if isEnglish {
			return "Annual"
		}
		return "Годовой"
	default:
		if months <= 0 {
			if isEnglish {
				return "Purchase"
			}
			return "Покупка"
		}
		if isEnglish {
			return fmt.Sprintf("%d months", months)
		}
		return fmt.Sprintf("%d мес.", months)
	}
}

func planLabelForPurchase(purchase *database.Purchase, months int, language string) string {
	label := planLabelForMonths(months, language)
	if purchase != nil && purchase.Days > 0 {
		label = planLabelForDays(purchase.Days, language)
	}
	if purchase == nil || purchase.PlanID == nil || !strings.Contains(strings.ToLower(strings.TrimSpace(*purchase.PlanID)), planbook.VariantUnlimited) {
		return label
	}
	if strings.HasPrefix(strings.ToLower(strings.TrimSpace(language)), "en") {
		return label + " · Unlimited"
	}
	return label + " · Безлимит"
}

func planLabelForDays(days int, language string) string {
	locale := strings.ToLower(strings.TrimSpace(language))
	if strings.HasPrefix(locale, "fa") {
		return fmt.Sprintf("%d روز", days)
	}
	if strings.HasPrefix(locale, "en") {
		if days == 1 {
			return "1 day"
		}
		return fmt.Sprintf("%d days", days)
	}
	word := "дней"
	if days%100 < 11 || days%100 > 14 {
		switch days % 10 {
		case 1:
			word = "день"
		case 2, 3, 4:
			word = "дня"
		}
	}
	return fmt.Sprintf("%d %s", days, word)
}

func paymentMethodTitleForPurchase(purchase *database.Purchase, language string) string {
	if purchase == nil {
		return ""
	}

	if title := strings.TrimSpace(valueOrEmpty(purchase.YookasaPaymentMethodTitle)); title != "" {
		return title
	}
	if methodType := strings.TrimSpace(valueOrEmpty(purchase.YookasaPaymentMethodType)); methodType != "" && purchase.InvoiceType != database.InvoiceTypeYookasa {
		return methodType
	}
	return paymentMethodFallbackTitle(purchase.InvoiceType, language)
}

func paymentMethodFallbackTitle(invoiceType database.InvoiceType, language string) string {
	isEnglish := strings.HasPrefix(strings.ToLower(strings.TrimSpace(language)), "en")
	switch invoiceType {
	case database.InvoiceTypeFree:
		if isEnglish {
			return "Free activation"
		}
		return "Бесплатная активация"
	case database.InvoiceTypeBalance:
		if isEnglish {
			return "Balance"
		}
		return "Баланс"
	case database.InvoiceTypeYookasa:
		if isEnglish {
			return "Bank card"
		}
		return "Банковская карта"
	case database.InvoiceTypeTelegram:
		if isEnglish {
			return "Telegram Stars"
		}
		return "Telegram Stars"
	case database.InvoiceTypeCrypto:
		if isEnglish {
			return "Crypto Pay"
		}
		return "Crypto Pay"
	case database.InvoiceTypeTribute, database.InvoiceTypeTributeShop:
		if isEnglish {
			return "Tribute"
		}
		return "Tribute"
	case database.InvoiceTypeAnore:
		return "anore.cc"
	case database.InvoiceTypeMulenPay:
		return "MulenPay"
	case database.InvoiceTypeAuraPay:
		return "AuraPay"
	case database.InvoiceTypeAntiloPay:
		return "AntiloPay"
	case database.InvoiceTypeParityPay:
		return "ParityPay"
	case database.InvoiceTypeLaveshka:
		return "Лавешка"
	case database.InvoiceTypeSmerch:
		return "Smerch"
	case database.InvoiceTypePayHot:
		return "PayHot"
	case database.InvoiceTypeDatagio:
		return "Datagio"
	case database.InvoiceTypeKassaAI:
		return "Kassa AI"
	case database.InvoiceTypeCloudPayments:
		return "CloudPayments"
	case database.InvoiceTypeP2P:
		if isEnglish {
			return "P2P transfer"
		}
		return "P2P перевод"
	default:
		if isEnglish {
			return "Payment"
		}
		return "Оплата"
	}
}

func valueOrEmpty(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}

func timeOrNil(value *time.Time) time.Time {
	if value == nil {
		return time.Time{}
	}
	return *value
}

func buildReviewUsername(sess *session) string {
	if sess == nil {
		return "user"
	}

	username := strings.TrimSpace(sess.User.Username)
	if username != "" {
		if strings.HasPrefix(username, "@") {
			return username
		}
		return "@" + username
	}

	firstName := strings.TrimSpace(sess.User.FirstName)
	if firstName != "" {
		return firstName
	}

	return "user"
}

func contextWithSessionTelegramProfile(ctx context.Context, sess *session) context.Context {
	if sess == nil {
		return ctx
	}
	if sess.Provider != sessionProviderTelegram {
		return ctx
	}

	ctx = context.WithValue(ctx, "username", strings.TrimSpace(sess.User.Username))
	ctx = context.WithValue(ctx, "telegramName", buildTelegramDisplayName(sess.User.FirstName, sess.User.LastName))
	return ctx
}

func buildTelegramDisplayName(firstName, lastName string) string {
	return strings.TrimSpace(strings.TrimSpace(firstName) + " " + strings.TrimSpace(lastName))
}

func mergeReviewTrafficLimit(currentBytes int64) int {
	current := maxInt64(currentBytes, 0)
	if current <= 0 {
		return int(reviewRewardTrafficBytes)
	}
	return int(current + reviewRewardTrafficBytes)
}

func normalizeReviewDeviceLimit(currentLimit int, active bool) int {
	if active {
		if currentLimit <= 0 {
			return 0
		}
		return currentLimit
	}

	if currentLimit > 0 {
		return currentLimit
	}

	return config.DeviceLimitForMonths(1)
}

func roundRating(value float64) float64 {
	if value <= 0 {
		return 0
	}
	return math.Round(value*10) / 10
}

func (h *Handler) buildSupportPayload(ctx context.Context, sess *session, customer *database.Customer, highestPurchase *database.Purchase) (supportPayload, error) {
	if h.supportRepository == nil {
		return supportPayload{
			IsAdmin:        sess.canAdmin("support.view"),
			OpenTickets:    []supportTicketPayload{},
			HistoryTickets: []supportTicketPayload{},
		}, nil
	}

	isAdmin := sess.canAdmin("support.view")
	var (
		openTickets    []database.SupportTicket
		historyTickets []database.SupportTicket
		err            error
	)

	if isAdmin {
		openTickets, err = h.supportRepository.ListTicketsForAdmin(ctx, database.SupportTicketStatusOpen)
		if err != nil {
			return supportPayload{}, err
		}
		historyTickets, err = h.supportRepository.ListTicketsForAdmin(ctx, database.SupportTicketStatusClosed)
		if err != nil {
			return supportPayload{}, err
		}
	} else {
		openTickets, err = h.supportRepository.ListTicketsByCustomer(ctx, customer.ID, database.SupportTicketStatusOpen)
		if err != nil {
			return supportPayload{}, err
		}
		historyTickets, err = h.supportRepository.ListTicketsByCustomer(ctx, customer.ID, database.SupportTicketStatusClosed)
		if err != nil {
			return supportPayload{}, err
		}
	}

	subscriptionLabel := h.buildSubscriptionLabel(customer, highestPurchase)
	h.enrichSupportTickets(ctx, openTickets)
	h.enrichSupportTickets(ctx, historyTickets)
	return supportPayload{
		IsAdmin:        isAdmin,
		OpenTickets:    h.buildSupportTicketListPayload(openTickets, isAdmin, subscriptionLabel),
		HistoryTickets: h.buildSupportTicketListPayload(historyTickets, isAdmin, subscriptionLabel),
	}, nil
}

func (h *Handler) buildSupportThreadPayload(ctx context.Context, sess *session, customer *database.Customer, ticket *database.SupportTicket) (*supportThreadPayload, error) {
	isAdmin := sess.canAdmin("support.view")
	h.enrichSupportTicketTelegramUsername(ctx, sess, ticket, isAdmin)
	h.enrichSupportTicket(ctx, ticket)
	messages, err := h.supportRepository.ListMessagesByTicket(ctx, ticket.ID)
	if err != nil {
		return nil, err
	}

	if isAdmin {
		if err := h.supportRepository.MarkSeenByAdmin(ctx, ticket.ID); err != nil {
			slog.Warn("mini app: failed to mark admin ticket as seen", "error", err, "ticketId", ticket.ID)
		}
		ticket.AdminUnreadCount = 0
	} else {
		if err := h.supportRepository.MarkSeenByCustomer(ctx, ticket.ID); err != nil {
			slog.Warn("mini app: failed to mark customer ticket as seen", "error", err, "ticketId", ticket.ID)
		}
		ticket.CustomerUnreadCount = 0
	}

	thinking := false
	canHandoff := false
	handedOff, err := h.supportRepository.AIHandedOff(ctx, ticket.ID)
	if err != nil {
		return nil, err
	}
	if !isAdmin && h.integrationSettings != nil {
		fields, enabled := h.integrationSettings.SupportAISettings()
		if enabled {
			canHandoff = !handedOff && ticket.Status == database.SupportTicketStatusOpen && supportAIAnswerCount(messages) >= supportAIHandoffAfter(fields)
			thinking, _ = h.supportRepository.AIThinking(ctx, ticket.ID)
		}
	}
	return &supportThreadPayload{
		CanClaim:   sess.canAdmin("support.reply") && ticket.Status == database.SupportTicketStatusOpen && ticket.OperatorTelegramID == 0,
		CanRelease: sess.canAdmin("support.reply") && ticket.Status == database.SupportTicketStatusOpen && ticket.OperatorTelegramID != 0 && (ticket.OperatorTelegramID == sess.User.ID || sess.access().IsOwner),
		CanHandoff: canHandoff,
		HandedOff:  handedOff,
		AIThinking: thinking,
		Ticket:     h.buildSupportTicketPayload(*ticket, isAdmin, ""),
		Messages:   buildSupportMessagePayloads(messages),
		CanReply:   ticket.Status == database.SupportTicketStatusOpen && (!isAdmin || sess.canAdmin("support.reply")),
		CanClose:   sess.canAdmin("support.close") && ticket.Status == database.SupportTicketStatusOpen,
	}, nil
}

func (h *Handler) enrichSupportTicketTelegramUsername(ctx context.Context, sess *session, ticket *database.SupportTicket, isAdmin bool) {
	if ticket == nil || strings.TrimSpace(ticket.CustomerUsername) != "" {
		return
	}

	username := ""
	if !isAdmin && sess != nil {
		username = sess.User.Username
	} else if isAdmin && h.telegramBot != nil {
		customer, err := h.customerRepository.FindById(ctx, ticket.CustomerID)
		if err != nil {
			slog.Warn("mini app: failed to load support customer for Telegram username", "error", err, "ticketId", ticket.ID)
			return
		}
		if customer == nil || customer.TelegramID == 0 {
			return
		}
		profileCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		chat, err := h.telegramBot.GetChat(profileCtx, &bot.GetChatParams{ChatID: customer.TelegramID})
		cancel()
		if err != nil {
			slog.Warn("mini app: failed to load support customer Telegram username", "error", err, "ticketId", ticket.ID)
			return
		}
		if chat != nil {
			username = chat.Username
		}
	}

	username = strings.TrimPrefix(strings.TrimSpace(username), "@")
	if username == "" {
		return
	}
	ticket.CustomerUsername = username
	if err := h.supportRepository.UpdateCustomerUsername(ctx, ticket.ID, username); err != nil {
		slog.Warn("mini app: failed to persist support customer Telegram username", "error", err, "ticketId", ticket.ID)
	}
}

func (h *Handler) enrichSupportTickets(ctx context.Context, tickets []database.SupportTicket) {
	for i := range tickets {
		h.enrichSupportTicket(ctx, &tickets[i])
	}
}

func (h *Handler) enrichSupportTicket(ctx context.Context, ticket *database.SupportTicket) {
	if ticket == nil {
		return
	}

	customer, err := h.customerRepository.FindById(ctx, ticket.CustomerID)
	if err != nil || customer == nil {
		return
	}

	highestPurchase, err := h.purchaseRepository.FindHighestSuccessfulPurchaseByCustomer(ctx, customer.ID)
	if err == nil {
		ticket.SubscriptionLabel = h.buildSubscriptionLabel(customer, highestPurchase)
	}
}

func (h *Handler) buildSupportTicketListPayload(tickets []database.SupportTicket, isAdmin bool, subscriptionLabel string) []supportTicketPayload {
	payload := make([]supportTicketPayload, 0, len(tickets))
	for _, ticket := range tickets {
		payload = append(payload, h.buildSupportTicketPayload(ticket, isAdmin, subscriptionLabel))
	}
	return payload
}

func (h *Handler) buildSupportTicketPayload(ticket database.SupportTicket, isAdmin bool, fallbackSubscriptionLabel string) supportTicketPayload {
	subscriptionLabel := strings.TrimSpace(ticket.SubscriptionLabel)
	if subscriptionLabel == "" {
		subscriptionLabel = strings.TrimSpace(fallbackSubscriptionLabel)
	}

	unreadCount := ticket.CustomerUnreadCount
	if isAdmin {
		unreadCount = ticket.AdminUnreadCount
	}

	return supportTicketPayload{
		OperatorName:      ticket.OperatorName,
		ID:                ticket.ID,
		Subject:           strings.TrimSpace(ticket.Subject),
		Preview:           strings.TrimSpace(ticket.LastMessagePreview),
		Status:            string(ticket.Status),
		UpdatedAt:         ticket.UpdatedAt.UTC().Format(time.RFC3339),
		CreatedAt:         ticket.CreatedAt.UTC().Format(time.RFC3339),
		UnreadCount:       unreadCount,
		CustomerName:      strings.TrimSpace(ticket.CustomerName),
		CustomerUsername:  strings.TrimSpace(ticket.CustomerUsername),
		SubscriptionLabel: subscriptionLabel,
	}
}

func buildSupportMessagePayloads(messages []database.SupportMessage) []supportMessagePayload {
	payload := make([]supportMessagePayload, 0, len(messages))
	for _, message := range messages {
		item := supportMessagePayload{
			ID:         message.ID,
			AuthorRole: string(message.AuthorRole),
			Body:       message.Body,
			CreatedAt:  message.CreatedAt.UTC().Format(time.RFC3339),
		}
		if message.MediaType != "" && message.MediaStorageName != "" {
			item.Attachment = &supportAttachmentPayload{
				Type:      message.MediaType,
				MIME:      message.MediaMIME,
				Name:      message.MediaOriginalName,
				SizeBytes: message.MediaSizeBytes,
			}
		}
		payload = append(payload, item)
	}
	return payload
}

func (h *Handler) loadSupportTicketForViewer(ctx context.Context, sess *session, customer *database.Customer, ticketID int64) (*database.SupportTicket, error) {
	if ticketID == 0 || h.supportRepository == nil {
		return nil, nil
	}

	ticket, err := h.supportRepository.FindTicketByID(ctx, ticketID)
	if err != nil || ticket == nil {
		return ticket, err
	}

	if sess.canAdmin("support.view") {
		return ticket, nil
	}
	if customer != nil && ticket.CustomerID == customer.ID {
		return ticket, nil
	}

	return nil, nil
}

func (h *Handler) buildSubscriptionLabel(customer *database.Customer, highestPurchase *database.Purchase) string {
	if customer == nil || customer.ExpireAt == nil || !customer.ExpireAt.After(time.Now()) {
		return "Нет подписки"
	}

	if highestPurchase != nil && highestPurchase.Days > 0 {
		return planLabelForDays(highestPurchase.Days, "ru")
	}
	if highestPurchase != nil && highestPurchase.Month > 0 {
		switch highestPurchase.Month {
		case 1:
			return "Месяц"
		case 3:
			return "3 Месяца"
		case 6:
			return "6 Месяцев"
		case 12:
			return "Годовой"
		}
	}

	if customer.TrialUsed {
		return "Пробный"
	}

	return "Подписка"
}

func (h *Handler) resolveSupportPanelUsername(ctx context.Context, customer *database.Customer) string {
	if h.remnawaveClient == nil || customer == nil {
		return ""
	}

	panelState, err := h.remnawaveClient.GetUserStateByTelegramID(ctx, customer.TelegramID)
	if err != nil || panelState == nil {
		return ""
	}

	return strings.TrimSpace(panelState.PanelUsername)
}

func sessionDisplayName(sess *session) string {
	if sess == nil {
		return ""
	}
	name := strings.TrimSpace(strings.TrimSpace(sess.User.FirstName + " " + sess.User.LastName))
	if name != "" {
		return name
	}
	if username := strings.TrimSpace(sess.User.Username); username != "" {
		return "@" + username
	}
	return strconv.FormatInt(sess.User.ID, 10)
}

func (h *Handler) trackDeviceNotifications(ctx context.Context, customer *database.Customer, subscription *database.CustomerSubscription, panelState *remnawave.UserState) {
	if h == nil || h.customerRepository == nil || h.telegramBot == nil || customer == nil || subscription == nil || subscription.ID <= 0 || panelState == nil {
		return
	}
	snapshot, valid := deviceNotificationSnapshotForPanelState(panelState)
	if !valid {
		return
	}
	added, limitReached, err := h.customerRepository.ClaimDeviceNotifications(ctx, customer.TelegramID, subscription.ID, snapshot)
	if err != nil {
		slog.Warn("mini app: claim device notifications", "error", err, "telegramId", utils.MaskHalfInt64(customer.TelegramID), "subscriptionId", subscription.ID)
		return
	}
	if added <= 0 && !limitReached {
		return
	}

	count := strconv.Itoa(panelState.UsedDevices)
	limit := strconv.Itoa(panelState.DeviceLimit)
	if panelState.DeviceLimit <= 0 {
		limit = "∞"
	}
	if added > 0 {
		template := "📱 <b>Новое устройство подключено</b>\n\nДобавлено: <b>{added}</b>\nУстройств: <b>{count}/{limit}</b>"
		if h.runtimeSettings != nil {
			template = h.runtimeSettings.ContentText("ru", "deviceAddedTemplate", template)
		}
		text := strings.NewReplacer("{added}", strconv.Itoa(added), "{count}", count, "{limit}", limit).Replace(template)
		h.sendMiniAppNotification(ctx, customer.TelegramID, text)
	}
	if limitReached {
		template := "⚠️ <b>Достигнут лимит устройств</b>\n\nПодключено <b>{count}</b> из <b>{limit}</b>. Удалите старое устройство или докупите дополнительные."
		if h.runtimeSettings != nil {
			template = h.runtimeSettings.ContentText("ru", "deviceLimitReachedTemplate", template)
		}
		text := strings.NewReplacer("{count}", count, "{limit}", limit).Replace(template)
		h.sendMiniAppNotification(ctx, customer.TelegramID, text)
	}
}

func (h *Handler) notifyAdminAboutReview(ctx context.Context, sess *session, review *database.Review) {
	adminID := config.GetAdminTelegramId()
	if h == nil || h.telegramBot == nil || adminID == 0 || review == nil {
		return
	}
	template := "⭐ <b>Новый отзыв</b>\n\nПользователь: <b>{name}</b>\nUsername: {username}\nОценка: <b>{rating}/5</b>\n\n<blockquote>{comment}</blockquote>"
	if h.runtimeSettings != nil {
		template = h.runtimeSettings.ContentText("ru", "reviewCreatedTemplate", template)
	}
	username := strings.TrimSpace(review.TelegramUsername)
	if username == "" && sess != nil {
		username = strings.TrimSpace(sess.User.Username)
	}
	if username == "" {
		username = "-"
	} else if !strings.HasPrefix(username, "@") {
		username = "@" + username
	}
	text := strings.NewReplacer(
		"{name}", html.EscapeString(sessionDisplayName(sess)),
		"{username}", html.EscapeString(username),
		"{rating}", strconv.Itoa(review.Rating),
		"{comment}", html.EscapeString(review.Comment),
	).Replace(template)
	h.sendMiniAppNotification(ctx, adminID, text)
}

func (h *Handler) notifyAdminAboutSupportTicket(ctx context.Context, ticket *database.SupportTicket, firstMessage string) {
	if ticket == nil {
		return
	}
	h.notifyAdminAboutSupportByPush(ctx, "Новое обращение", ticket, "support-ticket")
	if h.telegramBot == nil || config.GetAdminTelegramId() == 0 {
		return
	}

	text := renderSupportNotification(h.supportNotificationSettings().NewTicketText, ticket, firstMessage)
	h.sendMiniAppNotification(ctx, config.GetAdminTelegramId(), text)
}

func (h *Handler) notifySupportAsync(fn func(context.Context)) {
	if fn == nil {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), supportNotificationTimeout)
		defer cancel()
		fn(ctx)
	}()
}

func (h *Handler) notifyAdminAboutSupportReply(ctx context.Context, ticket *database.SupportTicket, message string) {
	if ticket == nil {
		return
	}
	h.notifyAdminAboutSupportByPush(ctx, "Ответ в обращении", ticket, "support-reply")
	if h.telegramBot == nil || config.GetAdminTelegramId() == 0 {
		return
	}

	text := renderSupportNotification(h.supportNotificationSettings().CustomerReplyText, ticket, message)
	h.sendMiniAppNotification(ctx, config.GetAdminTelegramId(), text)
}

func (h *Handler) notifyAdminAboutSupportByPush(ctx context.Context, title string, ticket *database.SupportTicket, tagPrefix string) {
	if h.webPushNotifier == nil || ticket == nil {
		return
	}
	identity := formatUsername(ticket.CustomerUsername)
	if identity == "—" {
		identity = fallbackText(ticket.CustomerName, "Пользователь")
	}
	body := strings.Join([]string{identity, fallbackText(ticket.Subject, "Без темы")}, " · ")
	adminSupportURL := "/mini-app/?page=support"
	if h.adminBaseURL != "" {
		adminSupportURL = h.adminBaseURL + "/?page=support"
	}
	if err := h.webPushNotifier.Notify(ctx, adminnotify.Event{
		Title: title,
		Body:  body,
		URL:   adminSupportURL,
		Tag:   fmt.Sprintf("%s-%d-%d", tagPrefix, ticket.ID, time.Now().UnixNano()),
	}); err != nil {
		slog.Warn("mini app: admin support web push failed", "ticketId", ticket.ID, "error", err)
	}
}

func (h *Handler) notifyCustomerAboutSupportReply(ctx context.Context, ticket *database.SupportTicket, message string) {
	if h.telegramBot == nil || ticket == nil {
		return
	}

	customer, err := h.customerRepository.FindById(ctx, ticket.CustomerID)
	if err != nil || customer == nil {
		return
	}

	text := renderSupportNotification(h.supportNotificationSettings().AdminReplyText, ticket, message)
	h.sendMiniAppNotification(ctx, customer.TelegramID, text)
}

func (h *Handler) notifyCustomerAboutSupportClosed(ctx context.Context, ticket *database.SupportTicket) {
	if h.telegramBot == nil || ticket == nil {
		return
	}

	customer, err := h.customerRepository.FindById(ctx, ticket.CustomerID)
	if err != nil || customer == nil {
		return
	}

	text := renderSupportNotification(h.supportNotificationSettings().ClosedText, ticket, "")
	h.sendMiniAppNotification(ctx, customer.TelegramID, text)
}

func (h *Handler) StartSupportAutoCloser(ctx context.Context) {
	if h == nil || h.supportRepository == nil {
		return
	}

	go func() {
		h.autoCloseInactiveSupportTickets(ctx)

		ticker := time.NewTicker(time.Minute)
		defer ticker.Stop()

		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				h.autoCloseInactiveSupportTickets(ctx)
			}
		}
	}()
}

func (h *Handler) autoCloseInactiveSupportTickets(ctx context.Context) {
	const (
		inactivityPeriod = 24 * time.Hour
		batchSize        = 100
	)

	for {
		checkCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
		tickets, err := h.supportRepository.CloseInactiveAdminRepliedTickets(checkCtx, time.Now().UTC().Add(-inactivityPeriod), batchSize)
		cancel()
		if err != nil {
			if ctx.Err() == nil {
				slog.Warn("mini app: failed to auto-close inactive support tickets", "error", err)
			}
			return
		}

		for i := range tickets {
			notifyCtx, notifyCancel := context.WithTimeout(ctx, 5*time.Second)
			h.notifyCustomerAboutSupportClosed(notifyCtx, &tickets[i])
			notifyCancel()
		}
		if len(tickets) > 0 {
			slog.Info("mini app: inactive support tickets auto-closed", "count", len(tickets))
		}
		if len(tickets) < batchSize {
			return
		}
	}
}

func (h *Handler) sendMiniAppNotification(ctx context.Context, telegramID int64, text string) error {
	if h.telegramBot == nil || telegramID == 0 {
		return fmt.Errorf("notification recipient unavailable")
	}

	params := &bot.SendMessageParams{
		ChatID:    telegramID,
		Text:      text,
		ParseMode: models.ParseModeHTML,
	}

	if miniAppURL := config.GetMiniAppURL(); miniAppURL != "" {
		buttonSettings := h.supportNotificationSettings().OpenButton
		params.ReplyMarkup = models.InlineKeyboardMarkup{
			InlineKeyboard: [][]models.InlineKeyboardButton{
				{
					{
						Text:              buttonSettings.Text,
						IconCustomEmojiID: buttonSettings.IconCustomEmojiID,
						Style:             buttonSettings.Style,
						WebApp: &models.WebAppInfo{
							URL: miniAppURL,
						},
					},
				},
			},
		}
	}

	_, err := h.telegramBot.SendMessage(ctx, params)
	if err != nil {
		slog.Warn("mini app: failed to send support notification", "error", err, "telegramId", utils.MaskHalfInt64(telegramID))
	}
	return err
}

func (h *Handler) supportNotificationSettings() runtimeconfig.TelegramSupportSettings {
	if h.runtimeSettings == nil {
		return runtimeconfig.DefaultSettings().Content.Support
	}
	settings := h.runtimeSettings.Snapshot()
	return runtimeconfig.LocalizeTelegramDefaults(settings.Content, settings.Localization.Language).Support
}

func renderSupportNotification(template string, ticket *database.SupportTicket, message string) string {
	if ticket == nil {
		return ""
	}
	replacements := map[string]string{
		"{ticket_id}":    strconv.FormatInt(ticket.ID, 10),
		"{subject}":      supportNotificationText(fallbackText(ticket.Subject, "Без темы")),
		"{name}":         supportNotificationText(fallbackText(ticket.CustomerName, "Без имени")),
		"{username}":     supportNotificationText(formatUsername(ticket.CustomerUsername)),
		"{subscription}": supportNotificationText(fallbackText(ticket.SubscriptionLabel, "Нет подписки")),
		"{message}":      supportNotificationQuote(message),
	}
	text := strings.TrimSpace(template)
	for token, value := range replacements {
		text = strings.ReplaceAll(text, token, value)
	}
	if strings.TrimSpace(message) != "" && !strings.Contains(template, "{message}") {
		text += "\n\n" + supportNotificationQuote(message)
	}
	return text
}

func supportNotificationText(value string) string {
	return html.EscapeString(strings.TrimSpace(value))
}

func supportNotificationQuote(value string) string {
	text := strings.TrimSpace(value)
	if text == "" {
		text = "Без текста"
	}
	runes := []rune(text)
	if len(runes) > 700 {
		text = string(runes[:700]) + "..."
	}
	return "<blockquote>" + html.EscapeString(text) + "</blockquote>"
}

func fallbackText(value, fallback string) string {
	if strings.TrimSpace(value) == "" {
		return fallback
	}
	return strings.TrimSpace(value)
}

func customerGoogleSubject(customer *database.Customer) string {
	if customer == nil || customer.GoogleSubject == nil {
		return ""
	}
	return strings.TrimSpace(*customer.GoogleSubject)
}

func customerGoogleEmail(customer *database.Customer) string {
	if customer == nil || customer.GoogleEmail == nil {
		return ""
	}
	return strings.TrimSpace(*customer.GoogleEmail)
}

func formatUsername(username string) string {
	value := strings.TrimSpace(username)
	if value == "" {
		return "—"
	}
	if strings.HasPrefix(value, "@") {
		return value
	}
	return "@" + value
}

func maxInt(value, fallback int) int {
	if value < fallback {
		return fallback
	}
	return value
}

func maxInt64(value, fallback int64) int64 {
	if value < fallback {
		return fallback
	}
	return value
}

func (h *Handler) ensureCustomer(ctx context.Context, sess *session) (*database.Customer, error) {
	langCode := h.language()

	customer, err := h.customerRepository.FindByTelegramId(ctx, sess.User.ID)
	if err != nil {
		return nil, err
	}

	if customer == nil {
		if langCode == "" {
			langCode = config.DefaultLanguage()
		}
		customer, err = h.customerRepository.Create(ctx, &database.Customer{
			TelegramID: sess.User.ID,
			Language:   langCode,
		})
		if err != nil {
			return nil, err
		}

		if err := h.tryAttachReferral(ctx, sess, customer); err != nil {
			slog.Warn("mini app: attach referral", "error", err)
		}
		if err := h.tryAttachPartner(ctx, sess, customer); err != nil {
			slog.Warn("mini app: attach partner", "error", err)
		}

		if err := h.customerRepository.UpdateTelegramUsername(ctx, customer.ID, sess.User.Username); err != nil {
			return nil, err
		}
		if _, err := h.paymentService.ClaimPendingGifts(ctx, customer, sess.User.Username, sess.StartParam); err != nil {
			slog.Warn("mini app: claim pending gifts for new customer failed", "error", err, "telegramId", utils.MaskHalfInt64(customer.TelegramID))
		}
		return h.customerRepository.FindById(ctx, customer.ID)
	}
	if customer.Language != langCode {
		if err := h.customerRepository.UpdateFields(ctx, customer.ID, map[string]any{
			"language": langCode,
		}); err != nil {
			return nil, err
		}
		customer.Language = langCode
	}
	if err := h.customerRepository.UpdateTelegramUsername(ctx, customer.ID, sess.User.Username); err != nil {
		return nil, err
	}
	username := database.NormalizeTelegramUsername(sess.User.Username)
	customer.TelegramUsername = nil
	if username != "" {
		customer.TelegramUsername = &username
	}
	if _, err := h.paymentService.ClaimPendingGifts(ctx, customer, sess.User.Username, sess.StartParam); err != nil {
		slog.Warn("mini app: claim pending gifts failed", "error", err, "telegramId", utils.MaskHalfInt64(customer.TelegramID))
	} else if refreshed, refreshErr := h.customerRepository.FindById(ctx, customer.ID); refreshErr == nil && refreshed != nil {
		customer = refreshed
	}

	return customer, nil
}

func (h *Handler) tryAttachReferral(ctx context.Context, sess *session, customer *database.Customer) error {
	if !strings.HasPrefix(sess.StartParam, "ref_") {
		return nil
	}

	existingReferral, err := h.referralRepository.FindByReferee(ctx, customer.TelegramID)
	if err != nil || existingReferral != nil {
		return err
	}

	referrerID, err := strconv.ParseInt(strings.TrimPrefix(sess.StartParam, "ref_"), 10, 64)
	if err != nil || referrerID == customer.TelegramID {
		return err
	}

	referrer, err := h.customerRepository.FindByTelegramId(ctx, referrerID)
	if err != nil || referrer == nil {
		return err
	}

	_, err = h.referralRepository.Create(ctx, referrerID, customer.TelegramID)
	return err
}

func (h *Handler) tryAttachPartner(ctx context.Context, sess *session, customer *database.Customer) error {
	if h.partnerRepository == nil || customer == nil || !strings.HasPrefix(strings.ToLower(strings.TrimSpace(sess.StartParam)), "partner_") {
		return nil
	}
	code := strings.TrimSpace(sess.StartParam[len("partner_"):])
	partner, err := h.partnerRepository.FindActiveByCode(ctx, code)
	if err != nil || partner == nil || partner.CustomerID == customer.ID {
		return err
	}
	return h.partnerRepository.AttachReferral(ctx, partner.ID, customer.ID)
}

func (h *Handler) availablePaymentMethods(ctx context.Context, customer *database.Customer) (map[string]bool, error) {
	settings := runtimeconfig.DefaultSettings()
	if h.runtimeSettings != nil {
		settings = h.runtimeSettings.Snapshot()
	}
	service := payment.PaymentService{}
	if h.paymentService != nil {
		service = *h.paymentService
	}
	return service.AvailableMethods(ctx, customer, settings)
}
func (h *Handler) p2pDestinationForRequest(destinationID, senderReference string) (database.P2PDestinationSnapshot, error) {
	if strings.TrimSpace(senderReference) == "" {
		return database.P2PDestinationSnapshot{}, errors.New("укажите ФИО, номер счёта или другие данные отправителя")
	}
	if len([]rune(strings.TrimSpace(senderReference))) > 500 {
		return database.P2PDestinationSnapshot{}, errors.New("данные отправителя слишком длинные")
	}
	if h.integrationSettings == nil {
		return database.P2PDestinationSnapshot{}, errors.New("P2P-переводы не настроены")
	}
	raw, ok := h.integrationSettings.Config(integrations.ProviderP2P)
	if !ok {
		return database.P2PDestinationSnapshot{}, errors.New("P2P-переводы временно недоступны")
	}
	settings, err := integrations.ParseP2PConfig(raw)
	if err != nil {
		return database.P2PDestinationSnapshot{}, errors.New("реквизиты P2P-перевода настроены некорректно")
	}
	destinationID = strings.TrimSpace(destinationID)
	for _, destination := range settings.Destinations {
		if destination.ID == destinationID {
			return database.P2PDestinationSnapshot{
				ID: destination.ID, Title: destination.Title, Details: destination.Details, Description: destination.Description,
			}, nil
		}
	}
	return database.P2PDestinationSnapshot{}, errors.New("выберите реквизиты для перевода")
}

func (h *Handler) buildP2PPaymentPayload(enabled bool) *p2pPaymentPayload {
	if !enabled || h.integrationSettings == nil {
		return nil
	}
	raw, ok := h.integrationSettings.Config(integrations.ProviderP2P)
	if !ok {
		return nil
	}
	settings, err := integrations.ParseP2PConfig(raw)
	if err != nil {
		slog.Warn("mini app: invalid P2P integration config", "error", err)
		return nil
	}
	destinations := make([]p2pDestinationPayload, 0, len(settings.Destinations))
	for _, destination := range settings.Destinations {
		destinations = append(destinations, p2pDestinationPayload{
			ID: destination.ID, Title: destination.Title, Details: destination.Details, Description: destination.Description,
		})
	}
	return &p2pPaymentPayload{
		Destinations: destinations, FooterText: settings.FooterText,
		SenderLabel: settings.SenderLabel, SenderPlaceholder: settings.SenderPlaceholder,
	}
}

func (h *Handler) buildPlans() []planPayload {
	checkout := h.checkoutPlans()
	baseMonthly := 0
	for _, plan := range checkout {
		if plan.Months == 1 && plan.Variant == planbook.VariantRegular && plan.PriceRub > 0 && (baseMonthly <= 0 || plan.PriceRub < baseMonthly) {
			baseMonthly = plan.PriceRub
		}
	}

	plans := make([]planPayload, 0, len(checkout))
	bestIndex := -1
	bestSavings := -1

	for _, plan := range checkout {
		savings := 0
		if baseMonthly > 0 && plan.Months > 1 {
			fullPrice := baseMonthly * plan.Months
			savings = int(math.Round((1 - float64(plan.PriceRub)/float64(fullPrice)) * 100))
			if savings < 0 {
				savings = 0
			}
		}

		plans = append(plans, planPayload{
			ID:                    plan.ID,
			Name:                  plan.Name,
			Months:                plan.Months,
			Days:                  plan.Days,
			PriceRub:              plan.PriceRub,
			OriginalPriceRub:      plan.OriginalPriceRub,
			DiscountEndsAt:        plan.DiscountEndsAt,
			PriceStars:            plan.PriceStars,
			FreeOneTime:           plan.FreeOneTime,
			TrafficLimitBytes:     plan.TrafficLimitBytes,
			DeviceLimitCount:      plan.DeviceLimitCount,
			DeviceTrafficRules:    append([]planbook.DeviceTrafficRule(nil), plan.DeviceTrafficRules...),
			DeviceTrafficEnforced: plan.DeviceTrafficEnforced,
			Variant:               plan.Variant,
			SavingsPercent:        savings,
			Wide:                  plan.Wide,
			TitleRU:               h.planTitle(plan.ID, "ru"),
			TitleEN:               h.planTitle(plan.ID, "en"),
		})

		if savings > bestSavings {
			bestSavings = savings
			bestIndex = len(plans) - 1
		}
	}

	if bestIndex >= 0 && bestSavings > 0 {
		plans[bestIndex].Recommended = true
	}

	return plans
}

func (h *Handler) runtimeFeatureEnabled(name string) bool {
	if h.runtimeSettings == nil {
		return true
	}
	return h.runtimeSettings.FeatureEnabled(name)
}

func (h *Handler) language() string {
	if h.runtimeSettings == nil {
		return config.DefaultLanguage()
	}
	return h.runtimeSettings.Language()
}

func (h *Handler) runtimeLink(name, fallback string) string {
	if h.runtimeSettings == nil {
		return trimQuotes(fallback)
	}
	return trimQuotes(h.runtimeSettings.Link(name, fallback))
}

func (h *Handler) planTitle(planID, locale string) string {
	if h.runtimeSettings == nil {
		return ""
	}
	return h.runtimeSettings.PlanTitle(planID, locale)
}

func enabledValue(enabled bool, value string) string {
	if !enabled {
		return ""
	}
	return value
}

func runtimeFeatureForPath(path string) string {
	switch {
	case strings.HasPrefix(path, "/api/mini-app/auth/google/"):
		return "google"
	case strings.HasPrefix(path, "/api/mini-app/trial/"):
		return "trials"
	case strings.HasPrefix(path, "/api/mini-app/subscriptions/"):
		return "additional_subscriptions"
	case strings.HasPrefix(path, "/api/mini-app/promocode/"):
		return "promocodes"
	case strings.HasPrefix(path, "/api/mini-app/reviews/"):
		return "reviews"
	case strings.HasPrefix(path, "/api/mini-app/support/"):
		return "support"
	default:
		return ""
	}
}

func mapPaymentMethods(methods map[string]bool, order []string) []paymentMethodPayload {
	order = append(append([]string(nil), order...), runtimeconfig.DefaultPaymentMethodOrder()...)
	payload := make([]paymentMethodPayload, 0, len(order))
	seen := make(map[string]bool, len(order))
	for _, method := range order {
		if methods[method] && !seen[method] {
			payload = append(payload, paymentMethodPayload{ID: method})
			seen[method] = true
		}
	}
	return payload
}

func (h *Handler) mapPaymentMethods(methods map[string]bool, order []string) []paymentMethodPayload {
	payload := mapPaymentMethods(methods, order)
	if h.integrationSettings == nil {
		return payload
	}
	for index := range payload {
		switch payload[index].ID {
		case integrations.ProviderCisPay:
			cfg, ok := h.integrationSettings.Config(integrations.ProviderCisPay)
			payload[index].RecurringSupported = ok && strings.EqualFold(cfg["paymentMethod"], "SBP")
			if config.DaysInMonth() > 0 {
				payload[index].RecurringMaxMonths = 360 / config.DaysInMonth()
			}
		case integrations.ProviderRollyPay:
			cfg, ok := h.integrationSettings.Config(integrations.ProviderRollyPay)
			_, parseErr := uuid.Parse(cfg["terminalId"])
			payload[index].RecurringSupported = ok && parseErr == nil
		case integrations.ProviderFreeKassa:
			cfg, ok := h.integrationSettings.Config(integrations.ProviderFreeKassa)
			payload[index].RecurringSupported = ok && cfg["apiKey"] != "" && net.ParseIP(cfg["clientIP"]) != nil
		}
	}
	return payload
}

func mapPaymentMethod(method string) (database.InvoiceType, error) {
	return payment.InvoiceTypeForMethod(method)
}
func buildReferralShareURL(refCode int64, enabled bool, brandName string) string {
	referralTarget := buildReferralInviteURL(refCode, enabled)
	if referralTarget == "" {
		return ""
	}

	return fmt.Sprintf(
		"https://t.me/share/url?url=%s&text=%s",
		url.QueryEscape(referralTarget),
		url.QueryEscape(fmt.Sprintf("Подключайся к %s и забирай быстрый доступ без лишних настроек.", strings.TrimSpace(brandName))),
	)
}

func buildReferralInviteURL(refCode int64, enabled bool) string {
	botURL := strings.TrimRight(strings.TrimSpace(config.BotURL()), "/")
	if !enabled || botURL == "" || refCode <= 0 {
		return ""
	}
	return fmt.Sprintf("%s?start=ref_%d", botURL, refCode)
}

func referralRewardConfigured(reward runtimeconfig.ReferralRewardSettings) bool {
	return reward.Days > 0 || reward.TrafficGB > 0 ||
		(reward.BalanceMode == "fixed" && reward.BalanceRub > 0) ||
		(reward.BalanceMode == "percent" && reward.BalancePercent > 0)
}

func buildPaymentReturnTarget(purchaseID int64, status, returnTarget string) string {
	return buildPaymentReturnTargetForSurface(telegramBotUsername(), purchaseID, status, returnTarget)
}

func buildPaymentReturnTargetForSurface(username string, purchaseID int64, status, returnTarget string) string {
	switch strings.ToLower(strings.TrimSpace(returnTarget)) {
	case "web", "browser":
		return buildPaymentReturnWebTarget(purchaseID, normalizePaymentReturnStatus(status))
	}
	return buildPaymentReturnTargetForBot(username, purchaseID, status)
}

func buildPaymentReturnTargetForBot(username string, purchaseID int64, status string) string {
	status = normalizePaymentReturnStatus(status)
	username = strings.TrimSpace(username)
	if username != "" {
		target := &url.URL{Scheme: "https", Host: "t.me", Path: "/" + username}
		query := target.Query()
		query.Set("startapp", fmt.Sprintf("payment_return_%d_%s", purchaseID, status))
		target.RawQuery = query.Encode()
		return target.String()
	}

	return buildPaymentReturnWebTarget(purchaseID, status)
}

func buildPaymentReturnWebTarget(purchaseID int64, status string) string {
	target := &url.URL{Path: "/mini-app/"}
	query := target.Query()
	query.Set("paymentReturn", "1")
	query.Set("paymentStatus", status)
	if purchaseID > 0 {
		query.Set("purchaseId", strconv.FormatInt(purchaseID, 10))
	}
	query.Set("provider", "yookasa")
	target.RawQuery = query.Encode()
	return target.String()
}

func normalizePaymentReturnStatus(status string) string {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case string(database.PurchaseStatusPaid):
		return string(database.PurchaseStatusPaid)
	case string(database.PurchaseStatusPending), string(database.PurchaseStatusNew):
		return string(database.PurchaseStatusPending)
	}
	return string(database.PurchaseStatusCancel)
}

func formatOptionalTime(value time.Time) string {
	if value.IsZero() {
		return ""
	}
	return value.UTC().Format(time.RFC3339)
}

func daysLeft(expireAt time.Time) int {
	remaining := time.Until(expireAt)
	if remaining <= 0 {
		return 0
	}

	return int(math.Ceil(remaining.Hours() / 24))
}

func timePtrEqual(left, right *time.Time) bool {
	if left == nil || right == nil {
		return left == nil && right == nil
	}

	return left.UTC().Equal(right.UTC())
}

func stringPtrEqual(left, right *string) bool {
	if left == nil || right == nil {
		return left == nil && right == nil
	}

	return strings.TrimSpace(*left) == strings.TrimSpace(*right)
}

func trimQuotes(value string) string {
	return strings.Trim(value, "\"")
}

func stringPtr(value string) *string {
	return &value
}

func (h *Handler) writeJSON(w http.ResponseWriter, status int, payload any) {
	setAPIHeaders(w)
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func (h *Handler) decodeJSONRequest(w http.ResponseWriter, r *http.Request, maxBytes int64, target any) error {
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBytes))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		return err
	}

	var extra struct{}
	if err := decoder.Decode(&extra); err != io.EOF {
		return fmt.Errorf("request body must contain a single JSON object")
	}

	h.captureAdminActivityPayload(r, target)
	h.captureUserActivityPayload(r, target)
	return nil
}

func (h *Handler) writeError(w http.ResponseWriter, status int, code, message string) {
	h.writeErrorWithMeta(w, status, code, message, nil)
}

func (h *Handler) writeErrorWithMeta(w http.ResponseWriter, status int, code, message string, meta any) {
	if capture, ok := w.(interface{ RecordActivityError(string) }); ok {
		capture.RecordActivityError(code)
	}
	h.writeJSON(w, status, map[string]any{
		"ok": false,
		"error": map[string]any{
			"code":    code,
			"message": message,
			"meta":    meta,
		},
	})
}
