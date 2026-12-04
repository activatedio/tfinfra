package petstore_test

import (
	"context"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-framework/types/basetypes"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/activatedio/tfinfra/examples/petstore/generated"
)

// A proto3 optional integer (Feeding.daily_treats, an *int32 in Go) keeps
// unset apart from 0: null in Terraform is nil on the wire, and an explicit
// 0 is sent as 0 and reads back as 0, not null.
func TestPetResource_OptionalInteger(t *testing.T) {

	ctx := context.Background()

	feeding := func(treats types.Int64) types.Object {
		t.Helper()
		obj, diags := types.ObjectValueFrom(ctx, generated.PetFeedingAttrTypes(), generated.PetFeedingModel{
			Schedule:    types.StringValue("daily"),
			Foods:       types.ListNull(types.StringType),
			Notes:       types.MapNull(types.StringType),
			DailyTreats: treats,
		})
		require.False(t, diags.HasError(), diags)
		return obj
	}
	treatsOf := func(m *generated.PetModel) types.Int64 {
		t.Helper()
		var back generated.PetFeedingModel
		require.False(t, m.Feeding.As(ctx, &back, basetypes.ObjectAsOptions{}).HasError())
		return back.DailyTreats
	}

	cases := map[string]struct {
		in      types.Int64
		wantNil bool
		want    int32
	}{
		"null is unset": {in: types.Int64Null(), wantNil: true},
		"zero is sent":  {in: types.Int64Value(0), want: 0},
		"a value":       {in: types.Int64Value(3), want: 3},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, map[string]string{"store_id": "s1"})

			m := generated.NewPetModel()
			m.DisplayName = types.StringValue("Rex")
			m.Feeding = feeding(tc.in)

			created := h.create(t, m)

			stored := h.fake.pets[created.GetName().ValueString()].GetFeeding()
			require.NotNil(t, stored)
			if tc.wantNil {
				assert.Nil(t, stored.DailyTreats)
				assert.True(t, treatsOf(created).IsNull())
				return
			}
			require.NotNil(t, stored.DailyTreats)
			assert.Equal(t, tc.want, stored.GetDailyTreats())
			assert.Equal(t, int64(tc.want), treatsOf(created).ValueInt64())
		})
	}
}
