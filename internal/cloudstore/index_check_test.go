package cloudstore

import (
	"context"
	"maps"
	"slices"
	"strings"
	"testing"

	"cloud.google.com/go/firestore"
	pb "cloud.google.com/go/firestore/apiv1/firestorepb"
	"google.golang.org/api/option"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

// needsIndex says why Firestore would refuse a query on a new database, or returns "" if it would not.
// Firestore indexes each field by itself. A query on several fields only works if it compares all of
// them with ==. The emulator runs every query, so the tests check this themselves.
func needsIndex(q *pb.StructuredQuery) string {
	fields := map[string]bool{}
	onlyEqual := len(q.GetOrderBy()) == 0
	var walk func(f *pb.StructuredQuery_Filter)
	walk = func(f *pb.StructuredQuery_Filter) {
		if ff := f.GetFieldFilter(); ff != nil {
			fields[ff.GetField().GetFieldPath()] = true
			onlyEqual = onlyEqual && ff.GetOp() == pb.StructuredQuery_FieldFilter_EQUAL
		}
		if uf := f.GetUnaryFilter(); uf != nil {
			fields[uf.GetField().GetFieldPath()] = true
			onlyEqual = onlyEqual && uf.GetOp() == pb.StructuredQuery_UnaryFilter_IS_NULL
		}
		if cf := f.GetCompositeFilter(); cf != nil {
			onlyEqual = onlyEqual && cf.GetOp() == pb.StructuredQuery_CompositeFilter_AND
			for _, sub := range cf.GetFilters() {
				walk(sub)
			}
		}
	}
	walk(q.GetWhere())
	for _, o := range q.GetOrderBy() {
		fields[o.GetField().GetFieldPath()] = true
	}
	names := strings.Join(slices.Sorted(maps.Keys(fields)), ", ")
	if len(fields) > 1 && !onlyEqual {
		return "it filters or sorts by several fields (" + names + ")"
	}
	for _, from := range q.GetFrom() {
		if from.GetAllDescendants() && len(fields) > 0 {
			return "it filters or sorts a collection group (by " + names + ")"
		}
	}
	return ""
}

// refuseIndexQueries makes Firestore clients refuse the queries that production would refuse.
func refuseIndexQueries(t *testing.T) grpc.StreamClientInterceptor {
	return func(ctx context.Context, desc *grpc.StreamDesc, cc *grpc.ClientConn, method string, streamer grpc.Streamer, opts ...grpc.CallOption) (grpc.ClientStream, error) {
		cs, err := streamer(ctx, desc, cc, method, opts...)
		return &indexCheckStream{ClientStream: cs, t: t}, err
	}
}

type indexCheckStream struct {
	grpc.ClientStream
	t *testing.T
}

func (s *indexCheckStream) SendMsg(m any) error {
	var q *pb.StructuredQuery
	switch m := m.(type) {
	case *pb.RunQueryRequest:
		q = m.GetStructuredQuery()
	case *pb.RunAggregationQueryRequest:
		q = m.GetStructuredAggregationQuery().GetStructuredQuery()
	}
	if why := needsIndex(q); why != "" {
		s.t.Errorf("production would refuse a query on %q, because %s. Store a combined field instead, like cab_status_key.", q.GetFrom()[0].GetCollectionId(), why)
		return status.Error(codes.FailedPrecondition, "the query requires an index")
	}
	return s.ClientStream.SendMsg(m)
}

// This test needs no emulator.
func TestNeedsIndex(t *testing.T) {
	conn, err := grpc.NewClient("127.0.0.1:1", grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	cl, err := firestore.NewClient(context.Background(), "test", option.WithGRPCConn(conn))
	if err != nil {
		t.Fatal(err)
	}
	defer cl.Close()
	clips, group := cl.Collection("clips"), cl.CollectionGroup("profiles")
	for _, tc := range []struct {
		name string
		q    firestore.Query
		want bool
	}{
		{"everything", clips.Query, false},
		{"one filter", clips.Where("user_sub", "==", "a"), false},
		{"a range", clips.Where("expires_at", ">", 1).Where("expires_at", "<", 5), false},
		{"a sorted range", clips.Where("expires_at", ">", 1).OrderBy("expires_at", firestore.Desc), false},
		{"sort only", clips.OrderBy("created_at", firestore.Desc), false},
		{"one field in a list", clips.Where("status", "in", []string{"a", "b"}), false},
		{"several fields with ==", clips.Where("cab_id", "==", "a").Where("status", "==", "b"), false},
		{"several fields with == and null", clips.Where("cab_id", "==", "a").Where("status", "==", nil), false},
		{"filter and sort by another", clips.Where("user_sub", "==", "a").OrderBy("created_at", firestore.Desc), true},
		{"filter and range on another", clips.Where("user_sub", "==", "a").Where("created_at", ">", 1), true},
		{"filter and list on another", clips.Where("cab_id", "==", "a").Where("status", "in", []string{"a", "b"}), true},
		{"filter and not null on another", clips.Where("cab_id", "==", "a").Where("status", "!=", nil), true},
		{"sort by several", clips.OrderBy("a", firestore.Asc).OrderBy("b", firestore.Asc), true},
		{"either of two fields", clips.WhereEntity(firestore.OrFilter{Filters: []firestore.EntityFilter{
			firestore.PropertyFilter{Path: "a", Operator: "==", Value: 1}, firestore.PropertyFilter{Path: "b", Operator: "==", Value: 1}}}), true},
		{"whole collection group", group.Query, false},
		{"filtered collection group", group.Where("user_sub", "==", "a"), true},
	} {
		raw, err := tc.q.Serialize()
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		var req pb.RunQueryRequest
		if err := proto.Unmarshal(raw, &req); err != nil {
			t.Fatal(err)
		}
		if why := needsIndex(req.GetStructuredQuery()); (why != "") != tc.want {
			t.Errorf("%s: needsIndex = %q, want an index: %v", tc.name, why, tc.want)
		}
	}
}
