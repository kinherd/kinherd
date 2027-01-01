// SPDX-License-Identifier: Apache-2.0

package server

import "kinherd.dev/hub/server/internal/webhook"

// The names the budget and operator tests know the webhook package's functions by.
var (
	validateWebhookURL = webhook.Validate
	webhookClient      = webhook.Client
	publicAddr         = webhook.PublicAddr
	errString          = webhook.ErrString
)
