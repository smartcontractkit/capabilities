package action

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jonboulle/clockwork"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	caperrors "github.com/smartcontractkit/chainlink-common/pkg/capabilities/errors"
	"github.com/smartcontractkit/chainlink-common/pkg/logger"
	"github.com/smartcontractkit/chainlink-common/pkg/services/servicetest"
	"github.com/smartcontractkit/chainlink-common/pkg/settings/limits"
	"github.com/smartcontractkit/chainlink-common/pkg/types/core"
	"github.com/smartcontractkit/chainlink-protos/cre/go/sdk"
	"github.com/smartcontractkit/chainlink-protos/cre/go/values"
	valuespb "github.com/smartcontractkit/chainlink-protos/cre/go/values/pb"

	"github.com/smartcontractkit/capabilities/consensus/metrics"
	"github.com/smartcontractkit/capabilities/consensus/oracle"
	"github.com/smartcontractkit/capabilities/consensus/oracle/plugin"
	"github.com/smartcontractkit/capabilities/consensus/oracle/plugin/batching"
	"github.com/smartcontractkit/capabilities/consensus/oracle/types"
	"github.com/smartcontractkit/capabilities/libs/testutils"
)

// nestedListValue returns a Value with `wraps` Value->List levels around a string leaf (2*wraps+1 message levels).
func nestedListValue(wraps int) *valuespb.Value {
	v := &valuespb.Value{Value: &valuespb.Value_StringValue{StringValue: "x"}}
	for range wraps {
		v = &valuespb.Value{Value: &valuespb.Value_ListValue{ListValue: &valuespb.List{Fields: []*valuespb.Value{v}}}}
	}
	return v
}

// nestedMapValue returns a Value with `wraps` Value->Map->entry levels around a string leaf (3*wraps+1 decoder levels).
func nestedMapValue(wraps int) *valuespb.Value {
	v := &valuespb.Value{Value: &valuespb.Value_StringValue{StringValue: "x"}}
	for range wraps {
		v = &valuespb.Value{Value: &valuespb.Value_MapValue{MapValue: &valuespb.Map{Fields: map[string]*valuespb.Value{"k": v}}}}
	}
	return v
}

// nestedDescriptor returns a ConsensusDescriptor with `wraps` Descriptor->FieldsMap->entry levels (3*wraps+1 decoder levels).
func nestedDescriptor(wraps int) *sdk.ConsensusDescriptor {
	d := &sdk.ConsensusDescriptor{Descriptor_: &sdk.ConsensusDescriptor_Aggregation{Aggregation: sdk.AggregationType_AGGREGATION_TYPE_IDENTICAL}}
	for range wraps {
		d = &sdk.ConsensusDescriptor{Descriptor_: &sdk.ConsensusDescriptor_FieldsMap{FieldsMap: &sdk.FieldsMap{Fields: map[string]*sdk.ConsensusDescriptor{"k": d}}}}
	}
	return d
}

func identicalDescriptor() *sdk.ConsensusDescriptor {
	return &sdk.ConsensusDescriptor{Descriptor_: &sdk.ConsensusDescriptor_Aggregation{Aggregation: sdk.AggregationType_AGGREGATION_TYPE_IDENTICAL}}
}

func Test_exceedsMessageDepth(t *testing.T) {
	// Total depth is root + leaf + levelsPerWrap*wraps; the decoder counts each map entry as a level.
	tests := []struct {
		name          string
		levelsPerWrap int
		build         func(wraps int) *sdk.SimpleConsensusInputs
	}{
		{"default list", 2, func(w int) *sdk.SimpleConsensusInputs {
			return &sdk.SimpleConsensusInputs{Default: nestedListValue(w)}
		}},
		{"default map", 3, func(w int) *sdk.SimpleConsensusInputs {
			return &sdk.SimpleConsensusInputs{Default: nestedMapValue(w)}
		}},
		{"observation value", 2, func(w int) *sdk.SimpleConsensusInputs {
			return &sdk.SimpleConsensusInputs{Observation: &sdk.SimpleConsensusInputs_Value{Value: nestedListValue(w)}}
		}},
		{"descriptors", 3, func(w int) *sdk.SimpleConsensusInputs {
			return &sdk.SimpleConsensusInputs{Descriptors: nestedDescriptor(w)}
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			maxWraps := (maxInputMessageDepth - 2) / tt.levelsPerWrap
			require.False(t, mustExceedDepth(t, tt.build(maxWraps)))
			require.True(t, mustExceedDepth(t, tt.build(maxWraps+1)))
		})
	}
}

func mustExceedDepth(t *testing.T, m proto.Message) bool {
	t.Helper()
	exceeded, err := exceedsMessageDepth(m, maxInputMessageDepth)
	require.NoError(t, err)
	return exceeded
}

func Test_MaxDepthInputRoundTrip(t *testing.T) {
	ctx := t.Context()
	input := &sdk.SimpleConsensusInputs{
		Observation: &sdk.SimpleConsensusInputs_Value{Value: values.Proto(values.NewString("obs"))},
		Descriptors: identicalDescriptor(),
		Default:     nestedListValue((maxInputMessageDepth - 2) / 2),
	}
	require.False(t, mustExceedDepth(t, input))

	m, err := metrics.NewMetrics()
	require.NoError(t, err)
	ob := batching.NewObservationBatch(ctx, logger.Test(t), 1<<20, m)
	require.True(t, ob.AddObservation(ctx, &types.RequestObservation{
		Metadata:   &types.RequestMetaData{RequestId: "req"},
		ReceivedAt: timestamppb.Now(),
		Input:      input,
	}))
	b, err := ob.SerialiseObservationBatch(ctx)
	require.NoError(t, err)
	require.NoError(t, proto.Unmarshal(b, &types.Observation{}))
}

func newBoundsTestCapability(t *testing.T, maxRequestSizeBytes int) *consensusCapability {
	t.Helper()
	lggr := logger.Test(t)
	c, err := NewConsensusCapability(lggr, clockwork.NewRealClock(), time.Minute, limits.Factory{Logger: lggr})
	require.NoError(t, err)

	cfg, err := json.Marshal(&ConsensusCapabilityConfig{MaxRequestSizeBytes: maxRequestSizeBytes})
	require.NoError(t, err)
	require.NoError(t, c.Initialise(t.Context(), core.StandardCapabilitiesDependencies{
		Config:        string(cfg),
		OracleFactory: testutils.NewOracleFactory(t, lggr),
	}))
	servicetest.Run(t, c)
	return c
}

func requireCapErr(t *testing.T, err error, code caperrors.ErrorCode) {
	t.Helper()
	require.Error(t, err)
	var capErr caperrors.Error
	require.True(t, errors.As(err, &capErr), "expected caperrors.Error, got %T", err)
	require.Equal(t, code, capErr.Code())
	require.Equal(t, caperrors.OriginUser, capErr.Origin())
}

func Test_Simple_RejectsDeeplyNestedInput(t *testing.T) {
	c := newBoundsTestCapability(t, 0)

	input := &sdk.SimpleConsensusInputs{
		Observation: &sdk.SimpleConsensusInputs_Value{Value: values.Proto(values.NewString("obs"))},
		Descriptors: identicalDescriptor(),
		Default:     nestedListValue(maxInputMessageDepth / 2),
	}
	_, err := c.Simple(t.Context(), newRequestMetaData(), input)
	requireCapErr(t, err, caperrors.InvalidArgument)
	require.Contains(t, err.Error(), "nesting depth")
}

func Test_Simple_RejectsOversizedDescriptorsAndDefault(t *testing.T) {
	c := newBoundsTestCapability(t, 500)

	input := &sdk.SimpleConsensusInputs{
		Observation: &sdk.SimpleConsensusInputs_Value{Value: values.Proto(values.NewString("obs"))},
		Descriptors: identicalDescriptor(),
		Default:     values.Proto(values.NewString(strings.Repeat("d", 1000))),
	}
	_, err := c.Simple(t.Context(), newRequestMetaData(), input)
	requireCapErr(t, err, caperrors.LimitExceeded)
}

func Test_Simple_RejectsWhenErrorInputExceedsLimit(t *testing.T) {
	const limit = 500
	c := newBoundsTestCapability(t, limit)
	md := newRequestMetaData()

	mdSize := proto.Size(plugin.ToRequestMetaData(oracle.ConsensusRequestMetadata{
		RequestMetadata: md,
		KeyBundleID:     c.valueConsensusKeyBundleID,
		ReportID:        "0000",
		RequestType:     types.RequestType_VALUE_CONSENSUS,
	}))
	// Pick a Default so that Descriptors+Default+metadata lands exactly on the limit.
	var dd *sdk.SimpleConsensusInputs
	for n := range limit {
		candidate := &sdk.SimpleConsensusInputs{
			Descriptors: identicalDescriptor(),
			Default:     values.Proto(values.NewString(strings.Repeat("d", n))),
		}
		if proto.Size(candidate)+mdSize == limit {
			dd = candidate
			break
		}
	}
	require.NotNil(t, dd, "could not size Default to the limit")

	input := &sdk.SimpleConsensusInputs{
		Observation: &sdk.SimpleConsensusInputs_Value{Value: values.Proto(values.NewString("obs"))},
		Descriptors: dd.Descriptors,
		Default:     dd.Default,
	}
	_, err := c.Simple(t.Context(), md, input)
	requireCapErr(t, err, caperrors.LimitExceeded)
}

// An oversized observation must still fall back to Default, as before the Descriptors/Default size check.
func Test_Simple_OversizedObservationFallsBackToDefault(t *testing.T) {
	c := newBoundsTestCapability(t, 2000)

	input := &sdk.SimpleConsensusInputs{
		Observation: &sdk.SimpleConsensusInputs_Value{Value: values.Proto(values.NewString(strings.Repeat("o", 3000)))},
		Descriptors: identicalDescriptor(),
		Default:     values.Proto(values.NewInt64(7)),
	}
	res, err := c.Simple(t.Context(), newRequestMetaData(), input)
	require.NoError(t, err)
	require.True(t, proto.Equal(values.Proto(values.NewInt64(7)), res.Response), "got %v", res.Response)
}
