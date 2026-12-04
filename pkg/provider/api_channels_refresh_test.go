package provider

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/slack-go/slack"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

type mockChannelsSlackClient struct {
	SlackAPI
	mu            sync.Mutex
	calls         [][]string
	conversations func(ctx context.Context, params *slack.GetConversationsParameters) ([]slack.Channel, string, error)
}

func (m *mockChannelsSlackClient) GetConversationsContext(ctx context.Context, params *slack.GetConversationsParameters) ([]slack.Channel, string, error) {
	m.mu.Lock()
	var typesCopy []string
	if params != nil {
		typesCopy = append([]string(nil), params.Types...)
	}
	m.calls = append(m.calls, typesCopy)
	fn := m.conversations
	m.mu.Unlock()

	if fn != nil {
		return fn(ctx, params)
	}
	return nil, "", nil
}

func TestFetchAndStoreChannels_PaginationErrorPreservesCacheAndDisk(t *testing.T) {
	dir := t.TempDir()
	cachePath := filepath.Join(dir, "channels_cache_v2.json")

	initialDisk := []Channel{
		{ID: "C_OLD", Name: "#old"},
		{ID: "D_OLD", Name: "@alice", IsIM: true, User: "U1"},
	}
	diskBytes, err := json.MarshalIndent(initialDisk, "", "  ")
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(cachePath, diskBytes, 0600))

	initialSnapshot := &ChannelsCache{
		Channels: map[string]Channel{
			"C_OLD": initialDisk[0],
			"D_OLD": initialDisk[1],
		},
		ChannelsInv: map[string]string{
			"#old":   "C_OLD",
			"@alice": "D_OLD",
		},
	}

	page := 0
	mockClient := &mockChannelsSlackClient{
		conversations: func(ctx context.Context, params *slack.GetConversationsParameters) ([]slack.Channel, string, error) {
			page++
			if page == 1 {
				return []slack.Channel{{
					GroupConversation: slack.GroupConversation{
						Conversation: slack.Conversation{ID: "C_PARTIAL", NameNormalized: "partial"},
						Name:         "partial",
					},
				}}, "cursor-2", nil
			}
			return nil, "", errors.New("slack rate limited")
		},
	}

	ap := NewTestProvider(mockClient, zap.NewNop(), nil, initialSnapshot, cachePath, 0)

	err = ap.fetchAndStoreChannels(context.Background())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "rate limited")

	snap := ap.ProvideChannelsMaps()
	assert.Contains(t, snap.Channels, "C_OLD")
	assert.Contains(t, snap.Channels, "D_OLD")
	assert.NotContains(t, snap.Channels, "C_PARTIAL")

	afterDisk, readErr := os.ReadFile(cachePath)
	require.NoError(t, readErr)
	assert.Equal(t, string(diskBytes), string(afterDisk))
}

func TestRefreshIMChannels_OnlyFetchesIMAndMergesWithoutLosingPublic(t *testing.T) {
	dir := t.TempDir()
	cachePath := filepath.Join(dir, "channels_cache_v2.json")

	users := &UsersCache{
		Users: map[string]slack.User{
			"U1": {ID: "U1", Name: "alice", RealName: "Alice"},
			"U2": {ID: "U2", Name: "bob", RealName: "Bob"},
		},
		UsersInv: map[string]string{"alice": "U1", "bob": "U2"},
	}
	initialSnapshot := &ChannelsCache{
		Channels: map[string]Channel{
			"C1": {ID: "C1", Name: "#general"},
			"C2": {ID: "C2", Name: "#dev", IsPrivate: true},
			"D1": {ID: "D1", Name: "@old-alice", IsIM: true, User: "U1"},
		},
		ChannelsInv: map[string]string{
			"#general":   "C1",
			"#dev":       "C2",
			"@old-alice": "D1",
		},
	}

	mockClient := &mockChannelsSlackClient{
		conversations: func(ctx context.Context, params *slack.GetConversationsParameters) ([]slack.Channel, string, error) {
			require.NotNil(t, params)
			assert.Equal(t, []string{"im"}, params.Types)
			return []slack.Channel{
				{GroupConversation: slack.GroupConversation{Conversation: slack.Conversation{ID: "D1", IsIM: true, User: "U1"}}},
				{GroupConversation: slack.GroupConversation{Conversation: slack.Conversation{ID: "D2", IsIM: true, User: "U2"}}},
			}, "", nil
		},
	}

	ap := NewTestProvider(mockClient, zap.NewNop(), users, initialSnapshot, cachePath, 0)

	err := ap.RefreshIMChannels(context.Background())
	require.NoError(t, err)

	snap := ap.ProvideChannelsMaps()
	assert.Equal(t, "C1", snap.ChannelsInv["#general"])
	assert.Equal(t, "C2", snap.ChannelsInv["#dev"])
	assert.Equal(t, "D1", snap.ChannelsInv["@alice"])
	assert.Equal(t, "D2", snap.ChannelsInv["@bob"])
	_, hasStaleName := snap.ChannelsInv["@old-alice"]
	assert.False(t, hasStaleName)

	diskData, err := os.ReadFile(cachePath)
	require.NoError(t, err)
	var diskChannels []Channel
	require.NoError(t, json.Unmarshal(diskData, &diskChannels))
	ids := make(map[string]bool, len(diskChannels))
	for _, ch := range diskChannels {
		ids[ch.ID] = true
	}
	assert.True(t, ids["C1"])
	assert.True(t, ids["C2"])
	assert.True(t, ids["D1"])
	assert.True(t, ids["D2"])
}

func TestRefreshIMChannels_CoalescesConcurrentCallers(t *testing.T) {
	users := &UsersCache{
		Users: map[string]slack.User{
			"U2": {ID: "U2", Name: "bob", RealName: "Bob"},
		},
		UsersInv: map[string]string{"bob": "U2"},
	}

	started := make(chan struct{})
	release := make(chan struct{})
	var apiCalls atomic.Int32

	mockClient := &mockChannelsSlackClient{
		conversations: func(ctx context.Context, params *slack.GetConversationsParameters) ([]slack.Channel, string, error) {
			if apiCalls.Add(1) == 1 {
				close(started)
				<-release
			}
			return []slack.Channel{
				{GroupConversation: slack.GroupConversation{Conversation: slack.Conversation{ID: "D2", IsIM: true, User: "U2"}}},
			}, "", nil
		},
	}

	ap := NewTestProvider(mockClient, zap.NewNop(), users, nil, "", 30*time.Second)

	const callers = 5
	errs := make(chan error, callers)
	for i := 0; i < callers; i++ {
		go func() {
			errs <- ap.RefreshIMChannels(context.Background())
		}()
	}

	<-started
	// Give the remaining goroutines a brief moment to enter the coalesce wait path.
	time.Sleep(15 * time.Millisecond)
	close(release)

	for i := 0; i < callers; i++ {
		assert.NoError(t, <-errs)
	}
	assert.Equal(t, int32(1), apiCalls.Load())
	assert.Equal(t, "D2", ap.ProvideChannelsMaps().ChannelsInv["@bob"])
}

func TestFetchAndStoreChannels_ExitsOnContextCancelWhileLocked(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	mockClient := &mockChannelsSlackClient{
		conversations: func(ctx context.Context, params *slack.GetConversationsParameters) ([]slack.Channel, string, error) {
			close(started)
			<-release
			return []slack.Channel{{
				GroupConversation: slack.GroupConversation{
					Conversation: slack.Conversation{ID: "C1", NameNormalized: "general"},
					Name:         "general",
				},
			}}, "", nil
		},
	}

	ap := NewTestProvider(mockClient, zap.NewNop(), nil, nil, "", 0)

	doneFirst := make(chan error, 1)
	go func() {
		doneFirst <- ap.fetchAndStoreChannels(context.Background())
	}()

	<-started

	ctxSecond, cancelSecond := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancelSecond()

	start := time.Now()
	err := ap.fetchAndStoreChannels(ctxSecond)
	elapsed := time.Since(start)

	close(release)
	require.NoError(t, <-doneFirst)

	assert.ErrorIs(t, err, context.DeadlineExceeded)
	assert.Less(t, elapsed, 200*time.Millisecond)
}
