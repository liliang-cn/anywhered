package openclaw

import "testing"

// recorded is a real conversations_list result, kept verbatim — including the
// human-readable line before the JSON, which is what broke the first attempt at
// reading it, and the case difference between sessionKey and to, which is the
// whole reason this repair exists.
const recorded = `conversations: 1

{
  "conversations": [
    {
      "sessionKey": "agent:main:openclaw-weixin:direct:o9cq8090ya4xqrjld9t0q9fk6xla@im.wechat",
      "channel": "openclaw-weixin",
      "to": "o9cq8090YA4xqrJLd9T0q9fk6XLA@im.wechat",
      "accountId": "44eb63a65eca-im-bot",
      "label": "WeChat"
    }
  ]
}`

const lowerKey = "agent:main:openclaw-weixin:direct:o9cq8090ya4xqrjld9t0q9fk6xla@im.wechat"
const properKey = "agent:main:openclaw-weixin:direct:o9cq8090YA4xqrJLd9T0q9fk6XLA@im.wechat"

func TestSendableKeyRestoresTheRecipientsCase(t *testing.T) {
	// The published key cannot be delivered to: the WeChat context token is
	// stored under the original case, so a lowercased recipient finds none and
	// every send is refused with "prepare failed".
	if got := sendableKey(recorded, lowerKey); got != properKey {
		t.Fatalf("sendableKey = %q, want %q", got, properKey)
	}
}

func TestSendableKeyLeavesACorrectKeyAlone(t *testing.T) {
	if got := sendableKey(recorded, properKey); got != properKey {
		t.Fatalf("sendableKey = %q, want it unchanged", got)
	}
}

func TestSendableKeyKeepsTheConfiguredKeyWhenUnsure(t *testing.T) {
	// Guessing is worse than the caller's own configuration, so anything
	// unreadable, empty, or about another conversation leaves the key as given.
	for name, listing := range map[string]string{
		"not json":       "conversations: 0\n\nsomething went wrong",
		"empty":          "",
		"no such convo":  `{"conversations":[{"sessionKey":"agent:main:telegram:direct:42","to":"42"}]}`,
		"missing to":     `{"conversations":[{"sessionKey":"` + lowerKey + `"}]}`,
		"shape changed":  `{"items":[{"sessionKey":"` + lowerKey + `","to":"X"}]}`,
		"to but no keys": `{"conversations":[{"to":"X"}]}`,
	} {
		if got := sendableKey(listing, lowerKey); got != lowerKey {
			t.Errorf("%s: sendableKey = %q, want the configured key back", name, got)
		}
	}
}
