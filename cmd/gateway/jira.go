package main

import (
	"fmt"
	"os"

	"github.com/bot-loop/bot-runtime/gateway"
	"github.com/bot-loop/bot-runtime/gateway/jira"
)

func jiraWebhook() (gateway.Webhook, error) {
	secret, err := secretFile("GATEWAY_JIRA_SECRET_FILE")
	if err != nil {
		return gateway.Webhook{}, err
	}
	hook, err := jira.Webhook(secret, os.Getenv("GATEWAY_JIRA_SITE"), splitList(os.Getenv("GATEWAY_JIRA_PROJECTS")))
	if err != nil {
		return gateway.Webhook{}, fmt.Errorf("GATEWAY_JIRA_SITE, GATEWAY_JIRA_PROJECTS: %w", err)
	}
	return hook, nil
}
