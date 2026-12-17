package features

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"testing/synctest"
	"time"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
)

const (
	testAccountTag  = "123456"
	testAccountHash = 74 // switchThreshold of `accountTag`
)

func TestUnmarshalFeaturesRecord(t *testing.T) {
	tests := []struct {
		record             []byte
		expectedPercentage uint32
	}{
		{
			record:             []byte(`{"dv3_2":0}`),
			expectedPercentage: 0,
		},
		{
			record:             []byte(`{"dv3_2":39}`),
			expectedPercentage: 39,
		},
		{
			record:             []byte(`{"dv3_2":100}`),
			expectedPercentage: 100,
		},
		{
			record: []byte(`{}`), // Unmarshal to default struct if key is not present
		},
		{
			record: []byte(`{"kyber":768}`), // Unmarshal to default struct if key is not present
		},
		{
			record: []byte(`{"pq": 101,"dv3":100,"dv3_1":100}`), // Expired keys don't unmarshal to anything
		},
	}

	for _, test := range tests {
		var features featuresRecord
		err := json.Unmarshal(test.record, &features)
		require.NoError(t, err)
		require.Equal(t, test.expectedPercentage, features.DatagramV3Percentage, test)
	}
}

func TestFeaturePrecedenceEvaluationPostQuantum(t *testing.T) {
	t.Parallel()

	logger := zerolog.Nop()
	tests := []struct {
		name             string
		cli              bool
		cliFeatures      []string
		expectedFeatures []string
		expectedVersion  PostQuantumMode
	}{
		{
			name:            "default",
			cli:             false,
			expectedVersion: PostQuantumPrefer,
		},
		{
			name:             "user_specified",
			cli:              true,
			expectedFeatures: []string{FeaturePostQuantum, FeatureTunnelBootstrap},
			expectedVersion:  PostQuantumStrict,
		},
		{
			name:             "with local features",
			cli:              true,
			cliFeatures:      []string{FeatureDatagramV2},
			expectedFeatures: []string{FeatureDatagramV2, FeaturePostQuantum, FeatureTunnelBootstrap},
			expectedVersion:  PostQuantumStrict,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			resolver := &staticResolver{record: featuresRecord{}}
			selector, err := newFeatureSelector(t.Context(), test.name, &logger, resolver, test.cliFeatures, test.cli, time.Second)
			require.NoError(t, err)
			snapshot := selector.Snapshot()
			require.ElementsMatch(t, test.expectedFeatures, snapshot.FeaturesList)
			require.Equal(t, test.expectedVersion, snapshot.PostQuantum)
			require.Equal(t, test.cli, snapshot.SupportsTunnelBootstrap())
		})
	}
}

func TestFeaturePrecedenceEvaluationDatagramVersion(t *testing.T) {
	logger := zerolog.Nop()
	tests := []struct {
		name             string
		cli              []string
		remote           featuresRecord
		expectedFeatures []string
		expectedVersion  DatagramVersion
	}{
		{
			name:            "default",
			cli:             []string{},
			remote:          featuresRecord{},
			expectedVersion: DatagramV2,
		},
		{
			name:             "user_specified_v2",
			cli:              []string{FeatureDatagramV2},
			remote:           featuresRecord{},
			expectedFeatures: []string{FeatureDatagramV2},
			expectedVersion:  DatagramV2,
		},
		{
			name:             "user_specified_v3",
			cli:              []string{FeatureDatagramV3_2},
			remote:           featuresRecord{},
			expectedFeatures: []string{FeatureDatagramV3_2},
			expectedVersion:  FeatureDatagramV3_2,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			resolver := &staticResolver{record: test.remote}
			selector, err := newFeatureSelector(t.Context(), test.name, &logger, resolver, test.cli, false, time.Second)
			require.NoError(t, err)
			snapshot := selector.Snapshot()
			require.ElementsMatch(t, test.expectedFeatures, snapshot.FeaturesList)
			require.Equal(t, test.expectedVersion, snapshot.DatagramVersion)
		})
	}
}

func TestDeprecatedFeaturesRemoved(t *testing.T) {
	logger := zerolog.Nop()
	resolver := &staticResolver{record: featuresRecord{}}
	selector, err := newFeatureSelector(t.Context(), t.Name(), &logger, resolver, deprecatedFeatures, false, time.Second)
	require.NoError(t, err)
	snapshot := selector.Snapshot()
	require.Empty(t, snapshot.FeaturesList)
}

func TestTunnelBootstrapOptIn(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name        string
		record      string
		cli         []string
		pq          bool
		wantEnabled bool
	}{
		{name: "missing field", record: `{}`},
		{name: "zero percent", record: `{"support_tunnel_bootstrap":0}`},
		{name: "outside rollout", record: `{"support_tunnel_bootstrap":74}`},
		{name: "inside rollout", record: `{"support_tunnel_bootstrap":75}`, wantEnabled: true},
		{name: "CLI overrides zero percent", record: `{"support_tunnel_bootstrap":0}`, cli: []string{FeatureTunnelBootstrap}, wantEnabled: true},
		{name: "CLI and DNS opt in", record: `{"support_tunnel_bootstrap":100}`, cli: []string{FeatureTunnelBootstrap}, wantEnabled: true},
		{name: "CLI overrides lookup failure", cli: []string{FeatureTunnelBootstrap}, wantEnabled: true},
		{name: "lookup failure defaults off"},
		{name: "invalid record defaults off", record: `{"support_tunnel_bootstrap":100,"dv3_2":"invalid"}`},
		{name: "old name does not opt in", record: `{}`, cli: []string{"support_regionalization"}},
		{name: "postquantum feature flag alone does not opt in", record: `{}`, cli: []string{FeaturePostQuantum}},
		{name: "PQ overrides zero rollout", pq: true, record: `{"support_tunnel_bootstrap":0}`, wantEnabled: true},
		{name: "PQ overrides lookup failure", pq: true, wantEnabled: true},
		{name: "PQ overrides invalid record", pq: true, record: `{"dv3_2":"invalid"}`, wantEnabled: true},
		{name: "PQ deduplicates explicit opt-ins", pq: true, record: `{}`, cli: []string{FeatureTunnelBootstrap, FeaturePostQuantum}, wantEnabled: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			logger := zerolog.Nop()
			resolver := featureRecordResolver(func(context.Context) ([]byte, error) {
				if tc.record == "" {
					return nil, errors.New("no TXT record")
				}
				return []byte(tc.record), nil
			})
			selector, err := newFeatureSelector(t.Context(), testAccountTag, &logger, resolver, tc.cli, tc.pq, time.Hour)
			require.NoError(t, err)
			snapshot := selector.Snapshot()
			require.Equal(t, tc.wantEnabled, snapshot.SupportsTunnelBootstrap())
			if tc.pq {
				require.Equal(t, PostQuantumStrict, snapshot.PostQuantum)
				require.ElementsMatch(t, []string{FeaturePostQuantum, FeatureTunnelBootstrap}, snapshot.FeaturesList)
			} else if tc.wantEnabled {
				require.Equal(t, []string{FeatureTunnelBootstrap}, snapshot.FeaturesList)
			}
		})
	}
}

func TestTunnelBootstrapRolloutDoesNotRefresh(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name      string
		pq        bool
		startup   string
		refreshed string
		want      bool
	}{
		{name: "stays off", startup: `{}`, refreshed: `{"support_tunnel_bootstrap":100,"dv3_2":100}`},
		{name: "stays on", startup: `{"support_tunnel_bootstrap":100}`, refreshed: `{"support_tunnel_bootstrap":0,"dv3_2":100}`, want: true},
		{name: "post-quantum stays on", pq: true, startup: `{"support_tunnel_bootstrap":0}`, refreshed: `{"support_tunnel_bootstrap":0,"dv3_2":100}`, want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				logger := zerolog.Nop()
				firstLookup := true
				resolver := featureRecordResolver(func(context.Context) ([]byte, error) {
					if firstLookup {
						firstLookup = false
						return []byte(tc.startup), nil
					}
					return []byte(tc.refreshed), nil
				})
				selector, err := newFeatureSelector(ctx, testAccountTag, &logger, resolver, nil, tc.pq, time.Minute)
				require.NoError(t, err)
				startup := selector.Snapshot()
				require.Equal(t, tc.want, startup.SupportsTunnelBootstrap())
				require.Equal(t, DatagramV2, startup.DatagramVersion)

				synctest.Wait() // Let the refresh loop start its ticker.
				time.Sleep(time.Minute)
				synctest.Wait()
				snapshot := selector.Snapshot()
				require.Equal(t, DatagramV3, snapshot.DatagramVersion, "the DNS refresh must take effect for dynamic features")
				require.Equal(t, tc.want, snapshot.SupportsTunnelBootstrap())
				if tc.pq {
					require.Equal(t, PostQuantumStrict, snapshot.PostQuantum)
					require.ElementsMatch(t, []string{FeaturePostQuantum, FeatureTunnelBootstrap, FeatureDatagramV3_2}, snapshot.FeaturesList)
				}
			})
		})
	}
}

type featureRecordResolver func(context.Context) ([]byte, error)

func (f featureRecordResolver) lookupRecord(ctx context.Context) ([]byte, error) { return f(ctx) }

func TestRefreshFeaturesRecord(t *testing.T) {
	percentages := []uint32{0, 10, testAccountHash - 1, testAccountHash, testAccountHash + 1, 100, 101, 1000}
	selector := newTestSelector(t, percentages, false, time.Minute)

	// Starting out should default to DatagramV2
	snapshot := selector.Snapshot()
	require.Equal(t, DatagramV2, snapshot.DatagramVersion)

	for _, percentage := range percentages {
		snapshot = selector.Snapshot()
		if percentage > testAccountHash {
			require.Equal(t, DatagramV3, snapshot.DatagramVersion)
		} else {
			require.Equal(t, DatagramV2, snapshot.DatagramVersion)
		}

		// Manually progress the next refresh
		_ = selector.refresh(t.Context())
	}

	// Make sure a resolver error doesn't override the last fetched features
	snapshot = selector.Snapshot()
	require.Equal(t, DatagramV3, snapshot.DatagramVersion)
}

func TestSnapshotIsolation(t *testing.T) {
	percentages := []uint32{testAccountHash, testAccountHash + 1}
	selector := newTestSelector(t, percentages, false, time.Minute)

	// Starting out should default to DatagramV2
	snapshot := selector.Snapshot()
	require.Equal(t, DatagramV2, snapshot.DatagramVersion)

	// Manually progress the next refresh
	_ = selector.refresh(t.Context())

	snapshot2 := selector.Snapshot()
	require.Equal(t, DatagramV3, snapshot2.DatagramVersion)
	require.NotEqual(t, snapshot.DatagramVersion, snapshot2.DatagramVersion)
}

func TestStaticFeatures(t *testing.T) {
	t.Parallel()

	percentages := []uint32{0}
	// PostQuantum Enabled from user flag
	selector := newTestSelector(t, percentages, true, time.Second)
	snapshot := selector.Snapshot()
	require.Equal(t, PostQuantumStrict, snapshot.PostQuantum)

	// PostQuantum Disabled (or not set)
	selector = newTestSelector(t, percentages, false, time.Second)
	snapshot = selector.Snapshot()
	require.Equal(t, PostQuantumPrefer, snapshot.PostQuantum)
}

func newTestSelector(t *testing.T, percentages []uint32, pq bool, refreshFreq time.Duration) *featureSelector {
	logger := zerolog.Nop()

	resolver := &mockResolver{
		percentages: percentages,
	}

	selector, err := newFeatureSelector(t.Context(), testAccountTag, &logger, resolver, []string{}, pq, refreshFreq)
	require.NoError(t, err)

	return selector
}

type mockResolver struct {
	nextIndex   int
	percentages []uint32
}

func (mr *mockResolver) lookupRecord(ctx context.Context) ([]byte, error) {
	if mr.nextIndex >= len(mr.percentages) {
		return nil, fmt.Errorf("no more record to lookup")
	}

	record, err := json.Marshal(featuresRecord{
		DatagramV3Percentage: mr.percentages[mr.nextIndex],
	})
	mr.nextIndex++

	return record, err
}

type staticResolver struct {
	record featuresRecord
}

func (r *staticResolver) lookupRecord(ctx context.Context) ([]byte, error) {
	return json.Marshal(r.record)
}
