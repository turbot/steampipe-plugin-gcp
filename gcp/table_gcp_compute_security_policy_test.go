package gcp

import (
	"testing"

	"github.com/turbot/steampipe-plugin-sdk/v6/grpc/proto"
	"github.com/turbot/steampipe-plugin-sdk/v6/plugin"
	"github.com/turbot/steampipe-plugin-sdk/v6/plugin/quals"
)

func stringQualValue(s string) *proto.QualValue {
	return &proto.QualValue{Value: &proto.QualValue_StringValue{StringValue: s}}
}

func listQualValue(values ...string) *proto.QualValue {
	list := &proto.QualValueList{}
	for _, v := range values {
		list.Values = append(list.Values, stringQualValue(v))
	}
	return &proto.QualValue{Value: &proto.QualValue_ListValue{ListValue: list}}
}

func equalsQuals(column string, value *proto.QualValue) *plugin.KeyColumnQuals {
	return &plugin.KeyColumnQuals{
		Name:  column,
		Quals: quals.QualSlice{{Column: column, Operator: "=", Value: value}},
	}
}

// When more than one key column has an IN list, the SDK does not fan out and
// passes the lists through. The filter must skip them instead of turning them
// into `name = ""`, which would return no rows.
func TestBuildComputeSecurityPolicyFilterParam(t *testing.T) {
	tests := []struct {
		name  string
		quals plugin.KeyColumnQualMap
		want  string
	}{
		{
			name:  "single string qual",
			quals: plugin.KeyColumnQualMap{"name": equalsQuals("name", stringQualValue("a"))},
			want:  `name = "a"`,
		},
		{
			name: "two list quals are not pushed down",
			quals: plugin.KeyColumnQualMap{
				"name": equalsQuals("name", listQualValue("a", "b")),
				"type": equalsQuals("type", listQualValue("CLOUD_ARMOR", "CLOUD_ARMOR_EDGE")),
			},
			want: "",
		},
		{
			name: "list qual is skipped, scalar quals are kept",
			quals: plugin.KeyColumnQualMap{
				"name": equalsQuals("name", listQualValue("a", "b")),
				"type": equalsQuals("type", stringQualValue("CLOUD_ARMOR")),
				"id":   equalsQuals("id", &proto.QualValue{Value: &proto.QualValue_Int64Value{Int64Value: 42}}),
			},
			want: `type = "CLOUD_ARMOR" AND id = 42`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := buildComputeSecurityPolicyFilterParam(tt.quals); got != tt.want {
				t.Errorf("got %q, want %q", got, tt.want)
			}
		})
	}
}
