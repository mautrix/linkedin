// mautrix-linkedin - A Matrix-LinkedIn puppeting bridge.
// Copyright (C) 2025 Sumner Evans
//
// This program is free software: you can redistribute it and/or modify
// it under the terms of the GNU Affero General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// This program is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
// GNU Affero General Public License for more details.
//
// You should have received a copy of the GNU Affero General Public License
// along with this program.  If not, see <https://www.gnu.org/licenses/>.

package linkedingo

const (
	linkedInVoyagerGraphQLURL                        = "https://www.linkedin.com/voyager/api/graphql"
	linkedInVoyagerMessagingGraphQLURL               = "https://www.linkedin.com/voyager/api/voyagerMessagingGraphQL/graphql"
	linkedInLogoutURL                                = "https://www.linkedin.com/uas/logout"
	linkedInMessagingBaseURL                         = "https://www.linkedin.com/messaging"
	linkedInMessagingDashMessengerConversationsURL   = "https://www.linkedin.com/voyager/api/voyagerMessagingDashMessengerConversations"
	linkedInRealtimeConnectURL                       = "https://www.linkedin.com/realtime/connect"
	linkedInRealtimeHeartbeatURL                     = "https://www.linkedin.com/realtime/realtimeFrontendClientConnectivityTracking"
	linkedInVoyagerCommonMeURL                       = "https://www.linkedin.com/voyager/api/me"
	linkedInVoyagerMediaUploadMetadataURL            = "https://www.linkedin.com/voyager/api/voyagerVideoDashMediaUploadMetadata"
	linkedInVoyagerProfileMediaUploadMetadataURL     = "https://www.linkedin.com/voyager/api/voyagerMediaUploadMetadata"
	linkedInVoyagerIdentityProfilesURL               = "https://www.linkedin.com/voyager/api/identity/profiles"
	linkedInVoyagerIdentityNormProfilesURL           = "https://www.linkedin.com/voyager/api/identity/normProfiles"
	linkedInOwnProfileURL                            = "https://www.linkedin.com/in/me/"
	linkedInVoyagerMessagingDashMessengerMessagesURL = "https://www.linkedin.com/voyager/api/voyagerMessagingDashMessengerMessages"
	linkedInVoyagerMessagingDeliveryAcksURL          = "https://www.linkedin.com/voyager/api/voyagerMessagingDashMessengerMessageDeliveryAcknowledgements"
	linkedInVoyagerNotificationsDashPushRegistration = "https://www.linkedin.com/voyager/api/voyagerNotificationsDashPushRegistration"
)

const LinkedInCookieJSESSIONID = "JSESSIONID"

const (
	contentTypeJSON                   = "application/json"
	contentTypeJSONPlaintextUTF8      = "application/json; charset=UTF-8"
	contentTypeJSONLinkedInNormalized = "application/vnd.linkedin.normalized+json+2.1"
	contentTypeGraphQL                = "application/graphql"
	contentTypeTextEventStream        = "text/event-stream"
	contentTypePlaintextUTF8          = "text/plain;charset=UTF-8"
)

const (
	RealtimeEventTopicConversations              = "conversationsTopic"
	RealtimeEventTopicConversationDelete         = "conversationDeletesTopic"
	RealtimeEventTopicMessageSeenReceipts        = "messageSeenReceiptsTopic"
	RealtimeEventTopicMessages                   = "messagesTopic"
	RealtimeEventTopicReplySuggestionV2          = "replySuggestionTopicV2"
	RealtimeEventTopicTabBadgeUpdate             = "tabBadgeUpdateTopic"
	RealtimeEventTopicTypingIndicators           = "typingIndicatorsTopic"
	RealtimeEventTopicInvitations                = "invitationsTopic"
	RealtimeEventTopicInAppAlerts                = "inAppAlertsTopic"
	RealtimeEventTopicMessageReactionSummaries   = "messageReactionSummariesTopic"
	RealtimeEventTopicSocialPermissionsPersonal  = "socialPermissionsPersonalTopic"
	RealtimeEventTopicJobPostingPersonal         = "jobPostingPersonalTopic"
	RealtimeEventTopicMessagingProgressIndicator = "messagingProgressIndicatorTopic"
	RealtimeEventTopicMessagingDataSync          = "messagingDataSyncTopic"
	RealtimeEventTopicPresenceStatus             = "presenceStatusTopic"
	RealtimeEventTopicSecondaryPreviewBanner     = "messagingSecondaryPreviewBannerTopic"
	RealtimeEventTopicMemberVerification         = "memberVerificationResultsPersonalTopic"
)

const (
	graphQLQueryIDMessengerConversations              = "messengerConversations.0d5e6781bbee71c3e51c8843c6519f48"
	graphQLQueryIDMessengerConversationsWithSyncToken = "messengerConversations.74c17e85611b60b7ba2700481151a316"
	graphQLQueryIDMessengerConversationsWithCursor    = "messengerConversations.9501074288a12f3ae9e3c7ea243bccbf"
	graphQLQueryIDMessengerConversationsByRecipients  = "messengerConversations.63990ee9d2202d495e1dbbbbbc7b330c"
	graphQLQueryIDMessengerMessagesByAnchorTimestamp  = "messengerMessages.d8ea76885a52fd5dc5c317078ab7c977"
	graphQLQueryIDMessengerMessagesByPrevCursor       = "messengerMessages.34c9888be71c8010fecfb575cb38308f"
	graphQLQueryIDVoyagerFeedDashUpdates              = "voyagerFeedDashUpdates.c2a318e55b634e20689c80e3dd11952e"
	graphQLQueryIDVoyagerMessagingTypeahead           = "voyagerMessagingDashMessagingTypeahead.7f566173ac0c94b510b3dc2b2a6763d4"
)
