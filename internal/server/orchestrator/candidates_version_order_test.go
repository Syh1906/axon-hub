package orchestrator

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/server/biz"
)

func TestVersionSuffixPatternInvalidatesAssociationCache(t *testing.T) {
	ctx, client := setupTest(t)
	channels := newTestChannelServiceForChannels(client)
	const older, newer = "deepseek-v4.1-flash-1213", "deepseek-v4.1-flash-1214"
	channels.SetEnabledChannelsForTest([]*biz.Channel{{Channel: &ent.Channel{
		ID: 1, Tags: []string{"DeepSeek"}, SupportedModels: []string{older, newer},
	}}})
	selector := NewDefaultSelector(channels, newTestModelService(client), newTestSystemService(client))
	model := &ent.Model{ModelID: "deepseek-flash", MatchType: objects.ModelMatchExact}
	for _, tc := range []struct{ pattern, first, second string }{
		{`^deepseek-v(?<version>\d+\.\d+)-flash-(\d{4})$`, older, newer},
		{`^deepseek-v(?<version>\d+\.\d+)-flash-(?<versionSuffix>\d{4})$`, newer, older},
	} {
		rule := &objects.ModelAssociation{
			Type: "channel_tags_regex", PreferLatestVersion: true,
			ChannelTagsRegex: &objects.ChannelTagsRegexAssociation{ChannelTags: []string{"DeepSeek"}, Pattern: tc.pattern},
		}
		got, err := selector.resolveAssociations(ctx, model, []*objects.ModelAssociation{rule})
		require.NoError(t, err)
		require.Len(t, got, 1)
		require.Len(t, got[0].models, 2)
		require.Equal(t, tc.first, got[0].models[0].ActualModel)
		require.Equal(t, tc.second, got[0].models[1].ActualModel)
	}
}

func TestRegexModelStaticAssociationCache(t *testing.T) {
	ctx, client := setupTest(t)
	channels := createTestChannels(t, ctx, client)
	selector := NewDefaultSelector(newTestChannelServiceForChannels(client), newTestModelService(client), newTestSystemService(client))
	model := &ent.Model{ModelID: "client-.*", MatchType: objects.ModelMatchRegex}
	assoc := &objects.ModelAssociation{Type: "regex", Regex: &objects.RegexAssociation{Pattern: `(?<version>.*)`}}
	rules := []*objects.ModelAssociation{assoc}
	_, err := selector.resolveAssociationsForRequest(ctx, model, rules, "client-a")
	require.NoError(t, err)
	entry := selector.associationCache["regex:client-.*"]
	require.NotNil(t, entry)
	_, err = selector.resolveAssociationsForRequest(ctx, model, rules, "client-b")
	require.NoError(t, err)
	require.Same(t, entry, selector.associationCache["regex:client-.*"])
	assoc.PreferLatestVersion = true
	_, err = selector.resolveAssociationsForRequest(ctx, model, rules, "client-b")
	require.NoError(t, err)
	require.NotSame(t, entry, selector.associationCache["regex:client-.*"])
	dynamic := []*objects.ModelAssociation{{Type: "channel_request", ChannelRequest: &objects.ChannelRequestAssociation{ChannelID: channels[0].ID}}}
	for _, id := range []string{"client-a", "client-b"} {
		result, err := selector.resolveAssociationsForRequest(ctx, model, dynamic, id)
		require.NoError(t, err)
		require.Equal(t, id, result[0].models[0].ActualModel)
	}
}

func TestModelVersionSettingsRoundTrip(t *testing.T) {
	ctx, client := setupTest(t)
	settings := &objects.ModelSettings{Associations: []*objects.ModelAssociation{{Type: "regex", PreferLatestVersion: true, Regex: &objects.RegexAssociation{Pattern: `^gpt-(?<version>[0-9]+(?:[.][0-9]+)*)-sol$`}}}}
	saved := client.Model.Create().SetModelID("version-roundtrip").SetName("Version test").SetIcon("test").SetGroup("test").SetDeveloper("test").SetModelCard(&objects.ModelCard{}).SetSettings(settings).SaveX(ctx)
	read := client.Model.GetX(ctx, saved.ID)
	require.True(t, read.Settings.Associations[0].PreferLatestVersion)
	read.Settings.Associations[0].PreferLatestVersion = false
	client.Model.UpdateOneID(saved.ID).SetSettings(read.Settings).SaveX(ctx)
	require.False(t, client.Model.GetX(ctx, saved.ID).Settings.Associations[0].PreferLatestVersion)
}
