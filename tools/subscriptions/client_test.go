package subscriptions_test

import (
	"encoding/json/v2"
	"strings"
	"sync"
	"testing"
	"time"

	"ganigeorgiev.com/pocketbase/pocketbase/tools/subscriptions"
)

func TestNewDefaultClient(t *testing.T) {
	c := subscriptions.NewDefaultClient()

	if c.Channel() == nil {
		t.Errorf("Expected channel to be initialized")
	}

	if c.Subscriptions() == nil {
		t.Errorf("Expected subscriptions map to be initialized")
	}

	if c.Id() == "" {
		t.Errorf("Expected unique id to be set")
	}
}

func TestId(t *testing.T) {
	clients := []*subscriptions.DefaultClient{
		subscriptions.NewDefaultClient(),
		subscriptions.NewDefaultClient(),
		subscriptions.NewDefaultClient(),
		subscriptions.NewDefaultClient(),
	}

	ids := map[string]struct{}{}
	for i, c := range clients {
		// check uniqueness
		if _, ok := ids[c.Id()]; ok {
			t.Errorf("(%d) Expected unique id, got %v", i, c.Id())
		} else {
			ids[c.Id()] = struct{}{}
		}

		// check length
		if len(c.Id()) != 40 {
			t.Errorf("(%d) Expected unique id to have 40 chars length, got %v", i, c.Id())
		}
	}
}

func TestChannel(t *testing.T) {
	c := subscriptions.NewDefaultClient()

	if c.Channel() == nil {
		t.Fatalf("Expected channel to be initialized, got")
	}
}

func TestSubscriptions(t *testing.T) {
	c := subscriptions.NewDefaultClient()

	if len(c.Subscriptions()) != 0 {
		t.Fatalf("Expected subscriptions to be empty")
	}

	c.Subscribe("sub1", "sub11", "sub2")

	scenarios := []struct {
		prefixes []string
		expected []string
	}{
		{nil, []string{"sub1", "sub11", "sub2"}},
		{[]string{"missing"}, nil},
		{[]string{"sub1"}, []string{"sub1", "sub11"}},
		{[]string{"sub2"}, []string{"sub2"}}, // with extra query start char
	}

	for _, s := range scenarios {
		t.Run(strings.Join(s.prefixes, ","), func(t *testing.T) {
			subs := c.Subscriptions(s.prefixes...)

			if len(subs) != len(s.expected) {
				t.Fatalf("Expected %d subscriptions, got %d", len(s.expected), len(subs))
			}

			for _, s := range s.expected {
				if _, ok := subs[s]; !ok {
					t.Fatalf("Missing subscription %q in \n%v", s, subs)
				}
			}
		})
	}
}

func TestSubscribe(t *testing.T) {
	c := subscriptions.NewDefaultClient()

	subs := []string{"", "sub1", "sub2", "sub3"}
	expected := []string{"sub1", "sub2", "sub3"}

	c.Subscribe(subs...) // empty string should be skipped

	if len(c.Subscriptions()) != 3 {
		t.Fatalf("Expected 3 subscriptions, got %v", c.Subscriptions())
	}

	for i, s := range expected {
		if !c.HasSubscription(s) {
			t.Errorf("(%d) Expected sub %s", i, s)
		}
	}
}

func TestSubscribeOptions(t *testing.T) {
	c := subscriptions.NewDefaultClient()

	sub1 := "test1"
	sub2 := `test2?options={"query":{"name":123},"headers":{"X-Token":456}}`

	c.Subscribe(sub1, sub2)

	subs := c.Subscriptions()

	scenarios := []struct {
		name            string
		expectedOptions string
	}{
		{sub1, `{"query":{},"headers":{}}`},
		{sub2, `{"query":{"name":"123"},"headers":{"x_token":"456"}}`},
	}

	for _, s := range scenarios {
		t.Run(s.name, func(t *testing.T) {
			options, ok := subs[s.name]
			if !ok {
				t.Fatalf("Missing subscription \n%q \nin \n%v", s.name, subs)
			}

			rawBytes, err := json.Marshal(options)
			if err != nil {
				t.Fatal(err)
			}
			rawStr := string(rawBytes)

			if rawStr != s.expectedOptions {
				t.Fatalf("Expected options\n%v\ngot\n%v", s.expectedOptions, rawStr)
			}
		})
	}
}

func TestUnsubscribe(t *testing.T) {
	c := subscriptions.NewDefaultClient()

	c.Subscribe("sub1", "sub2", "sub3")

	c.Unsubscribe("sub1")

	if c.HasSubscription("sub1") {
		t.Fatalf("Expected sub1 to be removed")
	}

	c.Unsubscribe( /* all */ )
	if len(c.Subscriptions()) != 0 {
		t.Fatalf("Expected all subscriptions to be removed, got %v", c.Subscriptions())
	}
}

func TestHasSubscription(t *testing.T) {
	c := subscriptions.NewDefaultClient()

	if c.HasSubscription("missing") {
		t.Error("Expected false, got true")
	}

	c.Subscribe("sub")

	if !c.HasSubscription("sub") {
		t.Error("Expected true, got false")
	}
}

func TestSetAndGet(t *testing.T) {
	c := subscriptions.NewDefaultClient()

	c.Set("demo", 1)

	result, _ := c.Get("demo").(int)

	if result != 1 {
		t.Errorf("Expected 1, got %v", result)
	}
}

func TestDiscard(t *testing.T) {
	c := subscriptions.NewDefaultClient()

	if v := c.IsDiscarded(); v {
		t.Fatal("Expected false, got true")
	}

	c.Discard()

	if v := c.IsDiscarded(); !v {
		t.Fatal("Expected true, got false")
	}
}

func TestSend(t *testing.T) {
	var mu sync.Mutex

	c := subscriptions.NewDefaultClient()

	received := []string{}
	go func() {
		for m := range c.Channel() {
			mu.Lock()
			received = append(received, m.Name)
			mu.Unlock()
		}
	}()

	c.Send(subscriptions.Message{Name: "m1"})
	c.Send(subscriptions.Message{Name: "m2"})
	c.Discard()
	c.Send(subscriptions.Message{Name: "m3"})
	c.Send(subscriptions.Message{Name: "m4"})
	time.Sleep(5 * time.Millisecond)

	expected := []string{"m1", "m2"}

	mu.Lock()
	defer mu.Unlock()
	if len(received) != len(expected) {
		t.Fatalf("Expected %d messages, got %d", len(expected), len(received))
	}
	for _, name := range expected {
		var exists bool
		for _, n := range received {
			if n == name {
				exists = true
				break
			}
		}
		if !exists {
			t.Fatalf("Missing expected %q message, got %v", name, received)
		}
	}
}

func TestHasSubscriptionPrefixEquivalence(t *testing.T) {
	topics := []string{
		"collectionA",
		"collectionA?options={\"query\":{\"a\":\"1\"}}",
		"collectionA/*",
		"collectionA/*?options={\"query\":{\"expand\":\"rel\"}}",
		"collectionA/rec1",
		"collectionA/rec1?options={\"query\":{\"fields\":\"id\"}}",
		"collectionAB",
		"collectionAB/*",
		"collectionAB/rec1",
		"id1",
		"id1?options={}",
		"a?b",
		"collectionA?",
		"collection",
	}

	prefixes := []string{
		"",
		"?",
		"collectionA?",
		"collectionA/*?",
		"collectionA/rec1?",
		"collectionA/rec1",
		"collectionA?options={\"query\":{\"a\":\"1\"}}",
		"collectionA?x",
		"collectionA/rec1?x",
		"collectionAB?",
		"collectionAB/*?",
		"collectionAB/rec1?",
		"id1?",
		"id2?",
		"a?",
		"a?b?",
		"collection",
		"collection?",
		"collectionA/*?options={\"query\":{\"expand\":\"rel\"}}",
	}

	prefixSets := [][]string{
		nil,
		{"collectionA?"},
		{"collectionA?", "collectionA/*?", "collectionA/rec1?"},
		{"collectionB?", "collectionAB/*?"},
		{"collectionA/rec1?", "id1?"},
		prefixes,
	}

	// empty client
	empty := subscriptions.NewDefaultClient()
	for _, set := range prefixSets {
		if empty.HasSubscriptionPrefix(set...) != (len(empty.Subscriptions(set...)) > 0) {
			t.Fatalf("empty client mismatch for prefixes %q", set)
		}
		if empty.HasSubscriptionPrefix(set...) {
			t.Fatalf("empty client must not match prefixes %q", set)
		}
	}

	// single-topic clients
	for _, topic := range topics {
		c := subscriptions.NewDefaultClient()
		c.Subscribe(topic)

		for _, prefix := range prefixes {
			want := len(c.Subscriptions(prefix)) > 0
			got := c.HasSubscriptionPrefix(prefix)
			if got != want {
				t.Fatalf("topic %q prefix %q: HasSubscriptionPrefix=%v, Subscriptions=%v", topic, prefix, got, want)
			}
		}

		for _, set := range prefixSets {
			want := len(c.Subscriptions(set...)) > 0
			got := c.HasSubscriptionPrefix(set...)
			if got != want {
				t.Fatalf("topic %q prefixes %q: HasSubscriptionPrefix=%v, Subscriptions=%v", topic, set, got, want)
			}
		}
	}

	// clients with multiple topics at once
	c := subscriptions.NewDefaultClient()
	c.Subscribe(topics...)
	for _, prefix := range prefixes {
		want := len(c.Subscriptions(prefix)) > 0
		got := c.HasSubscriptionPrefix(prefix)
		if got != want {
			t.Fatalf("multi topic prefix %q: HasSubscriptionPrefix=%v, Subscriptions=%v", prefix, got, want)
		}
	}
	for _, set := range prefixSets {
		want := len(c.Subscriptions(set...)) > 0
		got := c.HasSubscriptionPrefix(set...)
		if got != want {
			t.Fatalf("multi topic prefixes %q: HasSubscriptionPrefix=%v, Subscriptions=%v", set, got, want)
		}
	}
}

func TestHasSubscriptionPrefixDoesNotAllocate(t *testing.T) {
	c := subscriptions.NewDefaultClient()
	c.Subscribe("collectionA/*", "collectionA/rec1?options={}")

	allocs := testing.AllocsPerRun(100, func() {
		if !c.HasSubscriptionPrefix("collectionB?", "collectionA/rec1?") {
			t.Fatal("expected match")
		}
		if c.HasSubscriptionPrefix("collectionB?", "collectionAB/*?") {
			t.Fatal("expected no match")
		}
	})
	if allocs != 0 {
		t.Fatalf("expected 0 allocations, got %v", allocs)
	}
}
