package backend

import "testing"

func TestEpisodeMatch(t *testing.T) {
	provider := map[string]string{"tmdb": "123"}
	episodeFacts := func(providers map[string]string, signatures ...episodeDedupSignature) dedupFacts {
		return dedupFacts{
			typ:               "Episode",
			providers:         providers,
			episodeSignatures: signatures,
		}
	}
	signature := func(season, episode int, groups ...string) episodeDedupSignature {
		seriesGroups := make(map[string]struct{}, len(groups))
		for _, group := range groups {
			seriesGroups[group] = struct{}{}
		}
		return episodeDedupSignature{season: season, episode: episode, seriesGroups: seriesGroups}
	}

	tests := []struct {
		name string
		a    dedupFacts
		b    dedupFacts
		want bool
	}{
		{
			name: "same provider but different episode coordinates",
			a:    episodeFacts(provider, signature(1, 1, "series-a")),
			b:    episodeFacts(provider, signature(1, 22, "series-a")),
			want: false,
		},
		{
			name: "same provider and coordinates but disjoint series groups",
			a:    episodeFacts(provider, signature(1, 1, "series-a")),
			b:    episodeFacts(provider, signature(1, 1, "series-b")),
			want: false,
		},
		{
			name: "same provider and compatible signature",
			a:    episodeFacts(provider, signature(1, 1, "series-a", "shared")),
			b:    episodeFacts(provider, signature(1, 1, "shared")),
			want: true,
		},
		{
			name: "same provider and one missing signature",
			a:    episodeFacts(provider, signature(1, 1, "series-a")),
			b:    episodeFacts(provider),
			want: true,
		},
		{
			name: "provider conflict despite compatible signature",
			a:    episodeFacts(map[string]string{"tmdb": "123"}, signature(1, 1, "series-a")),
			b:    episodeFacts(map[string]string{"tmdb": "456"}, signature(1, 1, "series-a")),
			want: false,
		},
		{
			name: "matching signature without providers",
			a:    episodeFacts(nil, signature(1, 1, "series-a")),
			b:    episodeFacts(nil, signature(1, 1, "series-a")),
			want: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := episodeMatch(tt.a, tt.b); got != tt.want {
				t.Errorf("episodeMatch() = %t, want %t", got, tt.want)
			}
		})
	}
}
