// Copyright 2026 Dolthub, Inc.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package tests

import (
	"context"
	"fmt"
	"sort"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/primitive"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"

	"github.com/dolthub/dumbodb-parity-testing/harness"
)

// setupPlanner inserts 3000 documents whose item and source take many values
// and wide and type few, all but type indexed.
func setupPlanner(ctx context.Context, col *mongo.Collection) error {
	docs := make([]interface{}, 0, 3000)
	for i := 0; i < 3000; i++ {
		docs = append(docs, bson.D{{Key: "_id", Value: int32(i)}, {Key: "type", Value: int32(i % 10)}, {Key: "wide", Value: int32(i % 3)},
			{Key: "item", Value: int32(i % 100)}, {Key: "source", Value: int32(i % 140)}})
	}
	if _, err := col.InsertMany(ctx, docs); err != nil {
		return err
	}
	for _, field := range []string{"item", "source", "wide"} {
		if err := createIndex(ctx, col, bson.D{{Key: field, Value: 1}}); err != nil {
			return err
		}
	}
	return nil
}

func plannerOr(branches ...interface{}) bson.E { return bson.E{Key: "$or", Value: bson.A(branches)} }

func plannerEq(field string, v int32) bson.D { return bson.D{{Key: field, Value: v}} }

func plannerOps(field string, ops ...bson.E) bson.E { return bson.E{Key: field, Value: bson.D(ops)} }

// plannerRun runs the case's command and explains it.
func plannerRun(cmd func(col *mongo.Collection) bson.D, result string) func(context.Context, *mongo.Collection) (interface{}, error) {
	return func(ctx context.Context, col *mongo.Collection) (interface{}, error) {
		plan, err := cluExplain(cmd, "executionStats")(ctx, col)
		if err != nil {
			return nil, err
		}
		var res bson.D
		if err := col.Database().RunCommand(ctx, cmd(col)).Decode(&res); err != nil {
			return nil, err
		}
		out, _ := lookup(res, result)
		if cursor, ok := asDoc(out); ok {
			out, _ = lookup(cursor, "firstBatch")
		}
		return bson.D{{Key: "plan", Value: plan}, {Key: "result", Value: out}}, nil
	}
}

// TestPlannerChoice covers which of the clustered collection, an index and an
// $or's union reads a filter, for every command that plans one.
func TestPlannerChoice(t *testing.T) {
	item, source := plannerEq("item", 10), plannerEq("source", 20)
	or := plannerOr(item, source)
	wideOr := plannerOr(plannerEq("wide", 1), source)
	few := plannerOps("_id", bson.E{Key: "$gte", Value: int32(100)}, bson.E{Key: "$lt", Value: int32(103)})
	fewIn := plannerOps("_id", bson.E{Key: "$in", Value: bson.A{int32(100), int32(101), int32(102)}})
	most := plannerOps("_id", bson.E{Key: "$gte", Value: int32(100)})
	farIn := bson.E{Key: "$in", Value: bson.A{int32(1), int32(1000), int32(2900)}}
	typ := bson.E{Key: "type", Value: int32(0)}
	comment := bson.E{Key: "$comment", Value: "x"}
	and := func(clauses ...interface{}) bson.D { return bson.D{{Key: "$and", Value: bson.A(clauses)}} }
	sortBy := func(field string) bson.E { return bson.E{Key: "sort", Value: bson.D{{Key: field, Value: 1}}} }
	limit := bson.E{Key: "limit", Value: int32(1)}
	hint := func(field string) bson.E { return bson.E{Key: "hint", Value: bson.D{{Key: field, Value: 1}}} }
	batch := bson.E{Key: "batchSize", Value: int32(3000)}

	finds := []struct {
		name   string
		filter bson.D
		extra  []bson.E
	}{
		{"id_range_beside_or", bson.D{few, wideOr}, nil},
		{"id_in_beside_or", bson.D{wideOr, fewIn}, nil},
		{"wide_id_range_beside_or", bson.D{most, or}, nil},
		{"id_range_beside_indexed", bson.D{few, {Key: "wide", Value: int32(1)}}, nil},
		{"id_in_beside_indexed", bson.D{{Key: "wide", Value: int32(1)}, fewIn}, nil},
		{"wide_id_range_beside_indexed", bson.D{most, {Key: "item", Value: int32(10)}}, nil},
		{"id_range_beside_indexed_id_sort", bson.D{most, {Key: "wide", Value: int32(1)}}, []bson.E{sortBy("_id"), limit}},

		{"limit_lone_or", bson.D{or}, []bson.E{limit}},
		{"limit_or_beside_field", bson.D{or, typ}, []bson.E{limit}},
		{"limit_sibling_index", bson.D{wideOr, {Key: "item", Value: int32(10)}}, []bson.E{limit}},

		{"comment_beside_or", bson.D{comment, or}, nil},
		{"comment_beside_or_sorted", bson.D{or, comment}, []bson.E{sortBy("type"), limit}},
		{"comment_beside_field", bson.D{comment, {Key: "item", Value: int32(10)}}, nil},

		{"and_of_or", and(bson.D{or}), nil},
		{"and_of_or_and_field", and(bson.D{or}, bson.D{typ}), nil},
		{"and_of_two_ors", and(bson.D{plannerOr(plannerEq("wide", 1), plannerEq("source", 30))}, bson.D{or}), nil},
		{"and_of_id_bounds", and(bson.D{plannerOps("_id", bson.E{Key: "$gte", Value: int32(100)})}, bson.D{plannerOps("_id", bson.E{Key: "$lt", Value: int32(103)})}), nil},
		{"and_nested", and(and(bson.D{typ}, item)), nil},

		{"id_in_sorted_unindexed", bson.D{plannerOps("_id", farIn)}, []bson.E{sortBy("type")}},
		{"id_in_and_range", bson.D{plannerOps("_id", farIn, bson.E{Key: "$gte", Value: int32(500)})}, nil},
		{"id_in_and_ne", bson.D{plannerOps("_id", farIn, bson.E{Key: "$ne", Value: int32(1000)})}, nil},
		{"id_in_empty", bson.D{plannerOps("_id", bson.E{Key: "$in", Value: bson.A{}})}, nil},

		{"hint_beside_or", bson.D{typ, or}, []bson.E{hint("item")}},
		{"hint_lone_or", bson.D{or}, []bson.E{hint("item")}},
		{"hint_every_branch", bson.D{plannerOr(item, plannerEq("item", 20))}, []bson.E{hint("item")}},
		{"hint_id", bson.D{few, or}, []bson.E{hint("_id")}},
	}
	for _, tc := range finds {
		t.Run("find_"+tc.name, func(t *testing.T) {
			harness.PairTest(t, harness.TestCase{
				Name:      "PlannerChoice_find_" + tc.name,
				Support:   harness.DumboDBFull,
				Clustered: true,
				Setup:     setupPlanner,
				Run:       plannerRun(cluFindCmd(tc.filter, append([]bson.E{batch}, tc.extra...)...), "cursor"),
			})
		})
	}

	filters := []struct {
		name   string
		filter bson.D
	}{
		{"lone_or", bson.D{or}},
		{"or_residual_branch", bson.D{plannerOr(bson.D{{Key: "item", Value: int32(10)}, typ}, source)}},
		{"or_beside_field", bson.D{typ, or}},
		{"or_branch_without_index", bson.D{plannerOr(item, bson.D{typ})}},
		{"id_range_beside_or", bson.D{few, wideOr}},
		{"id_in_beside_indexed", bson.D{fewIn, {Key: "wide", Value: int32(1)}}},
		{"and_of_or", and(bson.D{or})},
	}
	for _, tc := range filters {
		cmds := []struct {
			name, result string
			cmd          func(col *mongo.Collection) bson.D
		}{
			{"count", "n", func(col *mongo.Collection) bson.D {
				return bson.D{{Key: "count", Value: col.Name()}, {Key: "query", Value: tc.filter}}
			}},
			{"distinct", "values", func(col *mongo.Collection) bson.D {
				return bson.D{{Key: "distinct", Value: col.Name()}, {Key: "key", Value: "wide"}, {Key: "query", Value: tc.filter}}
			}},
			{"update", "nModified", func(col *mongo.Collection) bson.D {
				return bson.D{{Key: "update", Value: col.Name()}, {Key: "updates", Value: bson.A{bson.D{{Key: "q", Value: tc.filter},
					{Key: "u", Value: bson.D{{Key: "$set", Value: bson.D{{Key: "x", Value: int32(1)}}}}}, {Key: "multi", Value: true}}}}}
			}},
			{"delete", "n", func(col *mongo.Collection) bson.D {
				return bson.D{{Key: "delete", Value: col.Name()}, {Key: "deletes", Value: bson.A{bson.D{{Key: "q", Value: tc.filter}, {Key: "limit", Value: int32(0)}}}}}
			}},
		}
		for _, c := range cmds {
			t.Run(c.name+"_"+tc.name, func(t *testing.T) {
				harness.PairTest(t, harness.TestCase{
					Name:      "PlannerChoice_" + c.name + "_" + tc.name,
					Support:   harness.DumboDBFull,
					Clustered: true,
					Setup:     setupPlanner,
					Run:       plannerRun(c.cmd, c.result),
				})
			})
		}
	}
}

// TestPlannerChoice_SparseMinKey: a sparse index lacks the documents without
// its field, which a MinKey bound matches, so the plan decides what a command
// returns or deletes.
func TestPlannerChoice_SparseMinKey(t *testing.T) {
	minKey := bson.D{{Key: "$gte", Value: primitive.MinKey{}}}
	odd := plannerOps("_id", bson.E{Key: "$in", Value: bson.A{int32(1), int32(3)}})
	or := plannerOr(bson.D{{Key: "s", Value: minKey}}, plannerEq("s", 4))
	setup := func(indexes ...string) func(context.Context, *mongo.Collection) error {
		return func(ctx context.Context, col *mongo.Collection) error {
			var docs []interface{}
			for i := int32(0); i < 10; i++ {
				d := bson.D{{Key: "_id", Value: i}}
				if i%2 == 0 {
					d = append(d, bson.E{Key: "s", Value: i})
				}
				docs = append(docs, d)
			}
			if _, err := col.InsertMany(ctx, docs); err != nil {
				return err
			}
			for i, kind := range indexes {
				// DumboDB lists indexes by name; these are created in that order.
				opts := options.Index().SetName(fmt.Sprintf("s_%d", i))
				if kind == "sparse" {
					opts.SetSparse(true)
				}
				if _, err := col.Indexes().CreateOne(ctx, mongo.IndexModel{Keys: bson.D{{Key: "s", Value: 1}}, Options: opts}); err != nil {
					return err
				}
			}
			return nil
		}
	}
	alone := bson.D{{Key: "s", Value: minKey}}
	limit := bson.E{Key: "limit", Value: int32(2)}
	for _, tc := range []struct {
		name    string
		indexes []string
		filter  bson.D
		extra   []bson.E
	}{
		{"id_in_beside_or", []string{"sparse"}, bson.D{odd, or}, nil},
		{"id_in_beside_field", []string{"sparse"}, bson.D{odd, {Key: "s", Value: minKey}}, nil},
		{"sparse_then_plain", []string{"sparse", "plain"}, alone, nil},
		{"plain_then_sparse", []string{"plain", "sparse"}, alone, nil},
		{"plain_then_sparse_sorted", []string{"plain", "sparse"}, alone, []bson.E{{Key: "sort", Value: bson.D{{Key: "s", Value: 1}}}}},
		{"sparse_then_plain_limit", []string{"sparse", "plain"}, alone, []bson.E{limit}},
		{"plain_then_sparse_limit", []string{"plain", "sparse"}, alone, []bson.E{limit}},
	} {
		t.Run("find_"+tc.name, func(t *testing.T) {
			harness.PairTest(t, harness.TestCase{
				Name:      "PlannerChoice_SparseMinKey_find_" + tc.name,
				Support:   harness.DumboDBFull,
				Clustered: true,
				Setup:     setup(tc.indexes...),
				Run:       plannerRun(cluFindCmd(tc.filter, tc.extra...), "cursor"),
			})
		})
	}
	t.Run("delete_id_in_beside_or", func(t *testing.T) {
		harness.PairTest(t, harness.TestCase{
			Name:      "PlannerChoice_SparseMinKey_delete_id_in_beside_or",
			Support:   harness.DumboDBFull,
			Clustered: true,
			Setup:     setup("sparse"),
			Run: func(ctx context.Context, col *mongo.Collection) (interface{}, error) {
				return col.DeleteMany(ctx, bson.D{odd, or})
			},
		})
	})
}

// TestCount_BoundsOfTwoTypes: two lower bounds of different types match no
// value but an array holding one of each.
func TestCount_BoundsOfTwoTypes(t *testing.T) {
	bounds := plannerOps("v", bson.E{Key: "$gt", Value: 8}, bson.E{Key: "$gte", Value: "B"})
	for name, filter := range map[string]bson.D{
		"alone":     {bounds},
		"in_or":     {plannerOr(bson.D{bounds}, plannerEq("v", 1))},
		"split_and": {{Key: "$and", Value: bson.A{bson.D{plannerOps("v", bson.E{Key: "$gt", Value: 8})}, bson.D{plannerOps("v", bson.E{Key: "$gte", Value: "B"})}}}},
	} {
		for _, array := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s_array_%t", name, array), func(t *testing.T) {
				harness.PairTest(t, harness.TestCase{
					Name:    fmt.Sprintf("Count_BoundsOfTwoTypes_%s_array_%t", name, array),
					Support: harness.DumboDBFull,
					Setup: func(ctx context.Context, col *mongo.Collection) error {
						docs := []interface{}{bson.D{{Key: "v", Value: 1}}, bson.D{{Key: "v", Value: 9}}, bson.D{{Key: "v", Value: "C"}}}
						if array {
							docs = append(docs, bson.D{{Key: "v", Value: bson.A{9, "C"}}})
						}
						if _, err := col.InsertMany(ctx, docs); err != nil {
							return err
						}
						return createIndex(ctx, col, bson.D{{Key: "v", Value: 1}})
					},
					Run: func(ctx context.Context, col *mongo.Collection) (interface{}, error) {
						var res bson.M
						err := col.Database().RunCommand(ctx, bson.D{{Key: "count", Value: col.Name()}, {Key: "query", Value: filter}}).Decode(&res)
						return res["n"], err
					},
				})
			})
		}
	}
}

// TestMinMaxKeyBesideEquality: every value is above MinKey and below MaxKey, so
// those bounds leave an equality on the same field its matches, wherever the
// filter writes them.
func TestMinMaxKeyBesideEquality(t *testing.T) {
	setup := func(ctx context.Context, col *mongo.Collection) error {
		var docs []interface{}
		for i := int32(0); i < 10; i++ {
			docs = append(docs, bson.D{{Key: "_id", Value: i}, {Key: "b", Value: i % 5}})
		}
		docs = append(docs, bson.D{{Key: "_id", Value: int32(10)}}, bson.D{{Key: "_id", Value: int32(11)}, {Key: "b", Value: "x"}},
			bson.D{{Key: "_id", Value: int32(12)}, {Key: "b", Value: primitive.MinKey{}}}, bson.D{{Key: "_id", Value: int32(13)}, {Key: "b", Value: primitive.MaxKey{}}})
		if _, err := col.InsertMany(ctx, docs); err != nil {
			return err
		}
		return createIndex(ctx, col, bson.D{{Key: "b", Value: 1}})
	}
	for _, op := range []string{"$gt", "$gte", "$lt", "$lte"} {
		for key, operand := range map[string]interface{}{"MinKey": primitive.MinKey{}, "MaxKey": primitive.MaxKey{}} {
			bound := bson.D{plannerOps("b", bson.E{Key: op, Value: operand})}
			for form, filter := range map[string]bson.D{
				"one_document":  {plannerOps("b", bson.E{Key: op, Value: operand}, bson.E{Key: "$eq", Value: 2})},
				"and":           {{Key: "$and", Value: bson.A{bound, plannerEq("b", 2)}}},
				"and_string":    {{Key: "$and", Value: bson.A{bound, bson.D{{Key: "b", Value: "x"}}}}},
				"one_branch_or": {{Key: "b", Value: 2}, plannerOr(bound)},
			} {
				name := key + "_" + op[1:] + "_" + form
				t.Run(name, func(t *testing.T) {
					harness.PairTest(t, harness.TestCase{
						Name:      "MinMaxKeyBesideEquality_" + name,
						Support:   harness.DumboDBFull,
						Clustered: true,
						Setup:     setup,
						Run: func(ctx context.Context, col *mongo.Collection) (interface{}, error) {
							docs, err := cluFindDocs(filter, options.Find().SetSort(bson.D{{Key: "_id", Value: 1}}))(ctx, col)
							if err != nil {
								return nil, err
							}
							n, err := col.CountDocuments(ctx, filter)
							if err != nil {
								return nil, err
							}
							updated, err := col.UpdateMany(ctx, filter, bson.D{{Key: "$set", Value: bson.D{{Key: "x", Value: 1}}}})
							if err != nil {
								return nil, err
							}
							deleted, err := col.DeleteMany(ctx, filter)
							if err != nil {
								return nil, err
							}
							return bson.D{{Key: "docs", Value: docs}, {Key: "count", Value: n},
								{Key: "updated", Value: updated.ModifiedCount}, {Key: "deleted", Value: deleted.DeletedCount}}, nil
						},
					})
				})
			}
		}
	}
}

// plannerReads returns what find, count, delete and explain give for filter.
func plannerReads(ctx context.Context, col *mongo.Collection, filter bson.D) (interface{}, error) {
	docs, err := cluFindDocs(filter, options.Find().SetSort(bson.D{{Key: "z", Value: 1}, {Key: "_id", Value: 1}}).SetProjection(bson.D{{Key: "_id", Value: 1}}))(ctx, col)
	if err != nil {
		return nil, err
	}
	unsorted, err := col.Find(ctx, filter)
	if err != nil {
		return nil, err
	}
	found := 0
	for unsorted.Next(ctx) {
		found++
	}
	if err := unsorted.Err(); err != nil {
		return nil, err
	}
	n, err := col.CountDocuments(ctx, filter)
	if err != nil {
		return nil, err
	}
	doc, err := explainRunExplain(ctx, col, bson.D{{Key: "find", Value: col.Name()}, {Key: "filter", Value: filter}}, "executionStats")
	if err != nil {
		return nil, err
	}
	deleted, err := col.DeleteMany(ctx, filter)
	if err != nil {
		return nil, err
	}
	return bson.D{{Key: "docs", Value: docs}, {Key: "found", Value: found}, {Key: "count", Value: n},
		{Key: "plan", Value: explainExtractCritical(doc)}, {Key: "deleted", Value: deleted.DeletedCount}}, nil
}

func plannerIndexes(ctx context.Context, col *mongo.Collection, docs []interface{}, sparse, plain bson.D) error {
	if _, err := col.InsertMany(ctx, docs); err != nil {
		return err
	}
	_, err := col.Indexes().CreateMany(ctx, []mongo.IndexModel{
		{Keys: sparse, Options: options.Index().SetName("a_sparse").SetSparse(true)},
		{Keys: plain, Options: options.Index().SetName("b_plain")},
	})
	return err
}

// TestPlannerChoice_LongTrial: each plan of a trial, and the trial of each $or
// branch, does up to 10,000 works, so one decided late still picks the index
// that holds every match. A branch is tried with the command's sort: one done
// in memory returns nothing until its scan ends, which the sparse index's does
// first.
func TestPlannerChoice_LongTrial(t *testing.T) {
	const total = 14990
	setup := func(ctx context.Context, col *mongo.Collection) error {
		var docs []interface{}
		for i := int32(0); i < total; i++ {
			d := bson.D{{Key: "_id", Value: i}, {Key: "b", Value: i}}
			if i%3 != 0 {
				d = append(d, bson.E{Key: "s", Value: total - i})
			}
			if i >= 5200 && i < 5650 {
				d = append(d, bson.E{Key: "z", Value: (i - 5200) / 150})
			}
			docs = append(docs, d)
		}
		return plannerIndexes(ctx, col, docs, bson.D{{Key: "s", Value: 1}}, bson.D{{Key: "b", Value: 1}})
	}
	branch := func(z int) bson.D {
		return bson.D{plannerOps("s", bson.E{Key: "$gte", Value: primitive.MinKey{}}), plannerOps("b", bson.E{Key: "$gte", Value: 0}), {Key: "z", Value: z}}
	}
	branches := bson.D{plannerOr(branch(0), branch(1), branch(2))}
	inMemory := bson.D{{Key: "z", Value: 1}, {Key: "_id", Value: 1}}
	for _, tc := range []struct {
		name   string
		filter bson.D
		sort   bson.D
	}{
		{"one_filter", branch(1), bson.D{}},
		{"one_filter_sorted", branch(1), inMemory},
		{"branches", branches, bson.D{}},
		{"branches_sorted", branches, inMemory},
	} {
		t.Run(tc.name, func(t *testing.T) {
			harness.PairTest(t, harness.TestCase{
				Name:      "PlannerChoice_LongTrial_" + tc.name,
				Support:   harness.DumboDBFull,
				Clustered: true,
				Setup:     setup,
				Run: func(ctx context.Context, col *mongo.Collection) (interface{}, error) {
					cur, err := col.Find(ctx, tc.filter, options.Find().SetSort(tc.sort).SetProjection(bson.D{{Key: "_id", Value: 1}}))
					if err != nil {
						return nil, err
					}
					var docs []struct {
						ID int32 `bson:"_id"`
					}
					if err := cur.All(ctx, &docs); err != nil {
						return nil, err
					}
					ids := make([]int, len(docs))
					for i, d := range docs {
						ids[i] = int(d.ID)
					}
					sort.Ints(ids)
					n, err := col.CountDocuments(ctx, tc.filter)
					if err != nil {
						return nil, err
					}
					deleted, err := col.DeleteMany(ctx, tc.filter)
					if err != nil {
						return nil, err
					}
					return bson.D{{Key: "ids", Value: ids}, {Key: "count", Value: n}, {Key: "deleted", Value: deleted.DeletedCount}}, nil
				},
			})
		})
	}
}

// TestPlannerChoice_CompoundAfterMinKey: a compound index bounds the fields
// after one a MinKey bound leaves open, skipping between the values of that
// one, so it beats a sparse index that leaves documents out. Which keys a scan
// meets first depends on the directions of the index.
func TestPlannerChoice_CompoundAfterMinKey(t *testing.T) {
	setup := func(a, e int) func(ctx context.Context, col *mongo.Collection) error {
		return func(ctx context.Context, col *mongo.Collection) error {
			var docs []interface{}
			for i := int32(0); i < 600; i++ {
				d := bson.D{{Key: "_id", Value: i}, {Key: "k", Value: i % 5}}
				if i%4 != 0 {
					d = append(d, bson.E{Key: "a", Value: i % 9})
				}
				if i%5 != 0 {
					d = append(d, bson.E{Key: "e", Value: i % 7})
				}
				docs = append(docs, d)
			}
			return plannerIndexes(ctx, col, docs, bson.D{{Key: "a", Value: 1}}, bson.D{{Key: "a", Value: a}, {Key: "e", Value: e}})
		}
	}
	min := plannerOps("a", bson.E{Key: "$gte", Value: primitive.MinKey{}})
	for _, tc := range []struct {
		name   string
		filter bson.D
	}{
		{"equality", bson.D{min, {Key: "e", Value: 3}}},
		{"range", bson.D{min, plannerOps("e", bson.E{Key: "$gt", Value: 2})}},
		{"two_sided_range", bson.D{min, plannerOps("e", bson.E{Key: "$gt", Value: 1}, bson.E{Key: "$lt", Value: 5})}},
		{"in", bson.D{min, plannerOps("e", bson.E{Key: "$in", Value: bson.A{1, 4}})}},
		{"in_null", bson.D{min, plannerOps("e", bson.E{Key: "$in", Value: bson.A{nil, 2}})}},
		{"ne", bson.D{min, plannerOps("e", bson.E{Key: "$ne", Value: 3})}},
		{"nin", bson.D{min, plannerOps("e", bson.E{Key: "$nin", Value: bson.A{1, 4}})}},
		{"not", bson.D{min, plannerOps("e", bson.E{Key: "$not", Value: bson.D{{Key: "$gt", Value: 3}}})}},
		{"null", bson.D{min, {Key: "e", Value: nil}}},
		{"not_null", bson.D{min, plannerOps("e", bson.E{Key: "$ne", Value: nil})}},
		{"exists", bson.D{min, plannerOps("e", bson.E{Key: "$exists", Value: true})}},
		{"not_exists", bson.D{min, plannerOps("e", bson.E{Key: "$exists", Value: false})}},
		{"no_match", bson.D{min, {Key: "e", Value: 77}}},
		{"inside_and", bson.D{{Key: "$and", Value: bson.A{bson.D{plannerOps("e", bson.E{Key: "$exists", Value: false})}}}, min}},
		{"beside_or", bson.D{min, plannerOr(plannerEq("e", 1), plannerEq("k", 2))}},
		{"every_key", bson.D{min, plannerOps("e", bson.E{Key: "$lte", Value: primitive.MaxKey{}})}},
	} {
		for _, dir := range [][2]int{{-1, 1}, {1, -1}, {1, 1}} {
			name := fmt.Sprintf("%s_%d_%d", tc.name, dir[0], dir[1])
			t.Run(name, func(t *testing.T) {
				harness.PairTest(t, harness.TestCase{
					Name:      "PlannerChoice_CompoundAfterMinKey_" + name,
					Support:   harness.DumboDBFull,
					Clustered: true,
					Setup:     setup(dir[0], dir[1]),
					Run: func(ctx context.Context, col *mongo.Collection) (interface{}, error) {
						byID, err := cluFindDocs(tc.filter, options.Find().SetSort(bson.D{{Key: "_id", Value: 1}}).SetLimit(5))(ctx, col)
						if err != nil {
							return nil, err
						}
						reads, err := plannerReads(ctx, col, tc.filter)
						return bson.D{{Key: "by_id", Value: byID}, {Key: "reads", Value: reads}}, err
					},
				})
			})
		}
	}
}

// plannerCounts returns the ids filter finds, sorted, and what both ways of counting
// give, which a covered plan can make differ from the find.
func plannerCounts(ctx context.Context, col *mongo.Collection, filter bson.D) (interface{}, error) {
	cur, err := col.Find(ctx, filter)
	if err != nil {
		return nil, err
	}
	var found []struct {
		ID int32 `bson:"_id"`
	}
	if err := cur.All(ctx, &found); err != nil {
		return nil, err
	}
	ids := make([]int, len(found))
	for i, d := range found {
		ids[i] = int(d.ID)
	}
	sort.Ints(ids)
	documents, err := col.CountDocuments(ctx, filter)
	if err != nil {
		return nil, err
	}
	var count struct{ N int64 }
	if err := col.Database().RunCommand(ctx, bson.D{{Key: "count", Value: col.Name()}, {Key: "query", Value: filter}}).Decode(&count); err != nil {
		return nil, err
	}
	return bson.D{{Key: "find", Value: ids}, {Key: "countDocuments", Value: documents}, {Key: "count", Value: count.N}}, nil
}

// TestPlannerChoice_BesideSparse: whether the sparse index on a wins under a
// MinKey bound decides which documents are returned, so it matters which
// conditions bound the plain index, and which its keys answer alone.
func TestPlannerChoice_BesideSparse(t *testing.T) {
	x := bson.D{{Key: "x", Value: 1}}
	setup := func(plain bson.D, e, f func(i int32) interface{}) func(context.Context, *mongo.Collection) error {
		return func(ctx context.Context, col *mongo.Collection) error {
			var docs []interface{}
			for i := int32(0); i < 300; i++ {
				d := bson.D{{Key: "_id", Value: i}, {Key: "e", Value: e(i)}, {Key: "f", Value: f(i)}}
				if i%5 != 0 {
					d = append(d, bson.E{Key: "a", Value: i})
				}
				docs = append(docs, d)
			}
			return plannerIndexes(ctx, col, docs, bson.D{{Key: "a", Value: 1}}, plain)
		}
	}
	id := func(i int32) interface{} { return i }
	mod7 := func(i int32) interface{} { return i % 7 }
	lastArray := func(i int32) interface{} {
		if i == 299 {
			return bson.A{1, 2}
		}
		return i
	}
	someNull := func(i int32) interface{} {
		if i%4 == 0 {
			return nil
		}
		return i % 7
	}
	someDocuments := func(i int32) interface{} {
		if i < 100 {
			return x
		}
		return i
	}
	someArrays := func(i int32) interface{} {
		if i%3 == 0 {
			return bson.A{i % 11, i % 7}
		}
		return i % 11
	}
	aef := bson.D{{Key: "a", Value: 1}, {Key: "e", Value: 1}, {Key: "f", Value: 1}}
	ae := bson.D{{Key: "a", Value: -1}, {Key: "e", Value: 1}}
	e := bson.D{{Key: "e", Value: 1}}
	six, _ := primitive.ParseDecimal128("6.0")
	op := func(name string, v interface{}) bson.E { return bson.E{Key: name, Value: v} }
	for _, tc := range []struct {
		name      string
		plain     bson.D
		e, f      func(i int32) interface{}
		condition interface{}
	}{
		{"covered_other_field_multikey", aef, mod7, lastArray, bson.D{op("$gte", 0)}},
		{"covered", aef, mod7, id, bson.D{op("$gte", 0)}},
		{"covered_nin_null", ae, someNull, id, bson.D{op("$nin", bson.A{2, nil})}},
		{"covered_ne_null", ae, someNull, id, bson.D{op("$ne", nil)}},
		{"covered_null", ae, someNull, id, nil},
		{"covered_mod", aef, mod7, lastArray, bson.D{op("$mod", bson.A{2, 1})}},
		{"covered_multikey_ne", ae, someArrays, id, bson.D{op("$ne", 3)}},
		{"ne_document", e, someDocuments, id, bson.D{op("$ne", x)}},
		{"nin_document", e, someDocuments, id, bson.D{op("$nin", bson.A{x, 200})}},
		{"not_document", e, someDocuments, id, bson.D{op("$not", bson.D{op("$eq", x)})}},
		{"not_gt_document", e, someDocuments, id, bson.D{op("$not", bson.D{op("$gte", x)})}},
		{"later_ne_document", ae, someDocuments, id, bson.D{op("$ne", x)}},
		{"later_nin_document", ae, someDocuments, id, bson.D{op("$nin", bson.A{x, 200})}},
		{"later_not_in_document", ae, someDocuments, id, bson.D{op("$not", bson.D{op("$in", bson.A{x, nil})})}},
		{"document", e, someDocuments, id, x},
		{"type_object", e, someDocuments, id, bson.D{op("$type", "object")}},
		{"not_decimal_range", e, mod7, id, bson.D{op("$not", bson.D{op("$lt", six)})}},
		{"array_range", e, someArrays, id, bson.D{op("$gt", bson.A{9, 1})}},
		{"exists_and_ne", e, someArrays, id, bson.D{op("$exists", true), op("$ne", 2)}},
		{"in_one_and_exists", e, someArrays, id, bson.D{op("$in", bson.A{4}), op("$exists", true)}},
		{"type_and_ne", e, someArrays, id, bson.D{op("$ne", 0), op("$type", "number")}},
		{"not_exists_and_ne", ae, someNull, id, bson.D{op("$exists", false), op("$ne", 2)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			filter := bson.D{plannerOps("a", op("$gte", primitive.MinKey{})), {Key: "e", Value: tc.condition}}
			harness.PairTest(t, harness.TestCase{
				Name:      "PlannerChoice_BesideSparse_" + tc.name,
				Support:   harness.DumboDBFull,
				Clustered: true,
				Setup:     setup(tc.plain, tc.e, tc.f),
				Run: func(ctx context.Context, col *mongo.Collection) (interface{}, error) {
					return plannerCounts(ctx, col, filter)
				},
			})
		})
	}
	for name, v := range map[string]interface{}{"document": x, "decimal": six, "array": bson.A{1, 2}, "number": 150} {
		t.Run("or_"+name, func(t *testing.T) {
			filter := bson.D{plannerOr(bson.D{plannerOps("a", op("$gte", primitive.MinKey{})), plannerOps("f", op("$lt", 290))}, bson.D{{Key: "e", Value: v}})}
			harness.PairTest(t, harness.TestCase{
				Name:      "PlannerChoice_BesideSparse_or_" + name,
				Support:   harness.DumboDBFull,
				Clustered: true,
				Setup:     setup(bson.D{{Key: "e", Value: 1}, {Key: "f", Value: 1}}, someDocuments, id),
				Run: func(ctx context.Context, col *mongo.Collection) (interface{}, error) {
					return plannerCounts(ctx, col, filter)
				},
			})
		})
	}
}

// TestPlannerChoice_LongNin: planning a $nin of many values takes no time to
// notice.
func TestPlannerChoice_LongNin(t *testing.T) {
	values := make(bson.A, 40_000)
	for i := range values {
		values[i] = int32(2 * i)
	}
	min := plannerOps("a", bson.E{Key: "$gte", Value: primitive.MinKey{}})
	failing := bson.E{Key: "$expr", Value: bson.D{{Key: "$lt", Value: bson.A{bson.D{{Key: "$add", Value: bson.A{"$e", 0}}}, 9}}}}
	for name, filter := range map[string]bson.D{
		"min_key":   {min, plannerOps("e", bson.E{Key: "$nin", Value: values})},
		"beside_in": {min, plannerOps("e", bson.E{Key: "$in", Value: append(bson.A{1, 3}, values...)}, bson.E{Key: "$nin", Value: values})},
		"expr":      {failing, plannerOps("e", bson.E{Key: "$nin", Value: values})},
	} {
		t.Run(name, func(t *testing.T) {
			harness.PairTest(t, harness.TestCase{
				Name:      "PlannerChoice_LongNin_" + name,
				Support:   harness.DumboDBFull,
				Clustered: true,
				Setup: func(ctx context.Context, col *mongo.Collection) error {
					var docs []interface{}
					for i := int32(0); i < 500; i++ {
						d := bson.D{{Key: "_id", Value: i}, {Key: "e", Value: i}}
						if i%4 != 0 {
							d = append(d, bson.E{Key: "a", Value: i})
						}
						docs = append(docs, d)
					}
					return plannerIndexes(ctx, col, docs, bson.D{{Key: "a", Value: 1}}, bson.D{{Key: "e", Value: 1}})
				},
				Run: cluFindDocs(filter, options.Find().SetMaxTime(5*time.Second)),
			})
		})
	}
}

// TestPlannerChoice_FindAndModifySort: the sort of a findAndModify, which it
// runs with a limit of one, takes part in choosing its plan, and so in which
// document it modifies.
func TestPlannerChoice_FindAndModifySort(t *testing.T) {
	setup := func(ctx context.Context, col *mongo.Collection) error {
		var docs []interface{}
		for i := int32(0); i < 300; i++ {
			d := bson.D{{Key: "_id", Value: i}}
			if i%4 != 0 {
				d = append(d, bson.E{Key: "a", Value: (i * 7) % 311})
			}
			if i%5 != 0 {
				d = append(d, bson.E{Key: "b", Value: (i * 11) % 307})
			}
			docs = append(docs, d)
		}
		return plannerIndexes(ctx, col, docs, bson.D{{Key: "a", Value: 1}}, bson.D{{Key: "b", Value: 1}})
	}
	min := plannerOps("a", bson.E{Key: "$gte", Value: primitive.MinKey{}})
	harness.PairTest(t, harness.TestCase{
		Name:      "PlannerChoice_FindAndModifySort",
		Support:   harness.DumboDBFull,
		Clustered: true,
		Setup:     setup,
		Run: func(ctx context.Context, col *mongo.Collection) (interface{}, error) {
			var out bson.A
			for _, filter := range []bson.D{
				{min, plannerOps("b", bson.E{Key: "$gte", Value: 0})},
				{min, plannerOps("b", bson.E{Key: "$gt", Value: 150})},
				{min, {Key: "b", Value: nil}},
			} {
				for _, sort := range []bson.D{
					{{Key: "_id", Value: 1}}, {{Key: "_id", Value: -1}}, {{Key: "a", Value: 1}, {Key: "_id", Value: 1}},
					{{Key: "a", Value: -1}}, {{Key: "b", Value: -1}, {Key: "_id", Value: 1}},
				} {
					var doc bson.D
					err := col.FindOneAndUpdate(ctx, filter, bson.D{{Key: "$inc", Value: bson.D{{Key: "x", Value: 1}}}}, options.FindOneAndUpdate().SetSort(sort)).Decode(&doc)
					if err != nil && err != mongo.ErrNoDocuments {
						return nil, err
					}
					out = append(out, bson.D{{Key: "filter", Value: filter}, {Key: "sort", Value: sort}, {Key: "doc", Value: doc}})
				}
			}
			return out, nil
		},
	})
}

// TestPlannerChoice_LateExprError: a trial gives each plan 10,000 works, and
// raises the error of a document that only the losing plan reads, however late.
func TestPlannerChoice_LateExprError(t *testing.T) {
	for _, position := range []int32{700, 6000} {
		name := fmt.Sprint(position)
		t.Run(name, func(t *testing.T) {
			harness.PairTest(t, harness.TestCase{
				Name:      "PlannerChoice_LateExprError_" + name,
				Support:   harness.DumboDBFull,
				Clustered: true,
				Setup: func(ctx context.Context, col *mongo.Collection) error {
					var docs []interface{}
					for i := int32(0); i < 20000; i++ {
						d := bson.D{{Key: "_id", Value: i}, {Key: "b", Value: i}, {Key: "a", Value: i - 10000}, {Key: "t", Value: 1}}
						if i == position {
							d[3].Value = "bad"
						}
						docs = append(docs, d)
					}
					if _, err := col.InsertMany(ctx, docs); err != nil {
						return err
					}
					if err := createIndex(ctx, col, bson.D{{Key: "a", Value: 1}}); err != nil {
						return err
					}
					return createIndex(ctx, col, bson.D{{Key: "b", Value: 1}})
				},
				Run: cluFindDocs(bson.D{plannerOps("a", bson.E{Key: "$gte", Value: 0}), plannerOps("b", bson.E{Key: "$gte", Value: 0}),
					{Key: "$expr", Value: bson.D{{Key: "$eq", Value: bson.A{bson.D{{Key: "$add", Value: bson.A{"$t", 1}}}, 77}}}}}),
			})
		})
	}
}

// TestDistinct_CompoundIndexKey: a distinct is answered from the keys of a
// compound index that holds its key after others.
func TestDistinct_CompoundIndexKey(t *testing.T) {
	setup := func(ctx context.Context, col *mongo.Collection) error {
		var docs []interface{}
		for i := int32(0); i < 60; i++ {
			docs = append(docs, bson.D{{Key: "_id", Value: i}, {Key: "a", Value: i % 6}, {Key: "e", Value: i % 2}, {Key: "f", Value: i % 5}})
		}
		if _, err := col.InsertMany(ctx, docs); err != nil {
			return err
		}
		return createIndex(ctx, col, bson.D{{Key: "a", Value: 1}, {Key: "e", Value: 1}})
	}
	for _, tc := range []struct {
		name, key string
		filter    bson.D
	}{
		{"after_an_equality", "e", plannerEq("a", 1)},
		{"after_no_match", "e", plannerEq("a", 77)},
		{"both_keys_filtered", "e", bson.D{{Key: "a", Value: 1}, plannerOps("e", bson.E{Key: "$gte", Value: 0})}},
		{"leading_key", "a", bson.D{{Key: "a", Value: 1}, plannerOps("e", bson.E{Key: "$gte", Value: 0})}},
		{"filter_outside_the_index", "e", bson.D{{Key: "a", Value: 1}, {Key: "f", Value: 1}}},
		{"key_outside_the_index", "f", plannerEq("a", 1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			harness.PairTest(t, harness.TestCase{
				Name:      "Distinct_CompoundIndexKey_" + tc.name,
				Support:   harness.DumboDBFull,
				Clustered: true,
				Setup:     setup,
				Run: func(ctx context.Context, col *mongo.Collection) (interface{}, error) {
					cmd := bson.D{{Key: "distinct", Value: col.Name()}, {Key: "key", Value: tc.key}, {Key: "query", Value: tc.filter}}
					doc, err := explainRunExplain(ctx, col, cmd, "queryPlanner")
					if err != nil {
						return nil, err
					}
					values, err := col.Distinct(ctx, tc.key, tc.filter)
					return bson.D{{Key: "plan", Value: explainExtractCritical(doc)}, {Key: "values", Value: values}}, err
				},
			})
		})
	}
}

// TestPlannerChoice_ExprError: with several indexes to choose from, a $expr
// that fails on a document any of them reads fails the command, though the
// index that would serve it reads none.
func TestPlannerChoice_ExprError(t *testing.T) {
	size := bson.E{Key: "$expr", Value: bson.D{{Key: "$eq", Value: bson.A{bson.D{{Key: "$size", Value: "$a"}}, 2}}}}
	none := bson.E{Key: "v", Value: 80}
	ne := func(v int) bson.E { return bson.E{Key: "b", Value: bson.D{{Key: "$ne", Value: v}}} }
	for _, tc := range []struct {
		name   string
		filter bson.D
	}{
		{"expr_first", bson.D{size, none, ne(5)}},
		{"expr_last", bson.D{none, ne(5), size}},
		{"in_and", bson.D{{Key: "$and", Value: bson.A{bson.D{none}, bson.D{ne(5)}, bson.D{size}}}}},
		{"in_or", bson.D{none, ne(5), plannerOr(bson.D{size}, plannerEq("z", 1))}},
		{"one_index", bson.D{none, size}},
		{"outside_the_bounds", bson.D{none, {Key: "b", Value: 7}, size}},
		{"dropped_by_the_bounds", bson.D{none, ne(1), size}},
	} {
		for name, run := range map[string]func(context.Context, *mongo.Collection) (interface{}, error){
			"find":                 cluFindDocs(tc.filter, options.Find()),
			"find_sorted_on_index": cluFindDocs(tc.filter, options.Find().SetSort(bson.D{{Key: "b", Value: 1}})),
			"count": func(ctx context.Context, col *mongo.Collection) (interface{}, error) {
				return col.CountDocuments(ctx, tc.filter)
			},
			"update": func(ctx context.Context, col *mongo.Collection) (interface{}, error) {
				return col.UpdateMany(ctx, tc.filter, bson.D{{Key: "$set", Value: bson.D{{Key: "x", Value: 1}}}})
			},
			"delete": func(ctx context.Context, col *mongo.Collection) (interface{}, error) {
				return col.DeleteMany(ctx, tc.filter)
			},
		} {
			t.Run(tc.name+"_"+name, func(t *testing.T) {
				harness.PairTest(t, harness.TestCase{
					Name:      "PlannerChoice_ExprError_" + tc.name + "_" + name,
					Support:   harness.DumboDBFull,
					Clustered: true,
					Setup: func(ctx context.Context, col *mongo.Collection) error {
						if _, err := col.InsertMany(ctx, []interface{}{
							bson.D{{Key: "_id", Value: 1}, {Key: "b", Value: 1}, {Key: "v", Value: 1}},
							bson.D{{Key: "_id", Value: 2}, {Key: "b", Value: 1}, {Key: "v", Value: 2}},
						}); err != nil {
							return err
						}
						if err := createIndex(ctx, col, bson.D{{Key: "b", Value: 1}}); err != nil {
							return err
						}
						return createIndex(ctx, col, bson.D{{Key: "v", Value: 1}})
					},
					Run: run,
				})
			})
		}
	}
}

// TestLongIn: an $in or $nin of many values matches as each value alone would,
// across number types, strings under a collation, null, arrays and documents.
func TestLongIn(t *testing.T) {
	decimal, err := primitive.ParseDecimal128("7.0")
	if err != nil {
		t.Fatal(err)
	}
	setup := func(ctx context.Context, col *mongo.Collection) error {
		_, err := col.InsertMany(ctx, []interface{}{
			bson.D{{Key: "_id", Value: 1}, {Key: "v", Value: int64(3)}},
			bson.D{{Key: "_id", Value: 2}, {Key: "v", Value: 7.0}},
			bson.D{{Key: "_id", Value: 3}, {Key: "v", Value: "b"}},
			bson.D{{Key: "_id", Value: 4}, {Key: "v", Value: nil}},
			bson.D{{Key: "_id", Value: 5}},
			bson.D{{Key: "_id", Value: 6}, {Key: "v", Value: bson.A{int32(500), int32(3)}}},
			bson.D{{Key: "_id", Value: 7}, {Key: "v", Value: bson.A{int32(1), int32(900)}}},
			bson.D{{Key: "_id", Value: 8}, {Key: "v", Value: bson.D{{Key: "x", Value: 1.0}}}},
			bson.D{{Key: "_id", Value: 9}, {Key: "v", Value: "abc"}},
			bson.D{{Key: "_id", Value: 10}, {Key: "v", Value: int32(999)}},
			bson.D{{Key: "_id", Value: 11}, {Key: "v", Value: bson.A{bson.A{int32(1), int32(900)}}}},
		})
		return err
	}
	values := bson.A{3.0, decimal, "B", bson.A{int32(1), int32(900)}, bson.D{{Key: "x", Value: int32(1)}}}
	for i := int32(1000); i < 1100; i++ {
		values = append(values, i)
	}
	find := func(op string, list bson.A, opts *options.FindOptions) func(context.Context, *mongo.Collection) (interface{}, error) {
		return cluFindDocs(bson.D{{Key: "v", Value: bson.D{{Key: op, Value: list}}}}, opts.SetSort(bson.D{{Key: "_id", Value: 1}}))
	}
	with := func(v ...interface{}) bson.A { return append(append(bson.A{}, values...), v...) }
	insensitive := func() *options.FindOptions {
		return options.Find().SetCollation(&options.Collation{Locale: "en", Strength: 2})
	}
	for _, tc := range []struct {
		name string
		run  func(context.Context, *mongo.Collection) (interface{}, error)
	}{
		{"in", find("$in", values, options.Find())},
		{"nin", find("$nin", values, options.Find())},
		{"in_collated", find("$in", values, insensitive())},
		{"nin_collated", find("$nin", values, insensitive())},
		{"in_null", find("$in", with(nil), options.Find())},
		{"in_regex", find("$in", with(primitive.Regex{Pattern: "^a"}), options.Find())},
		{"in_operator_document", find("$in", with(bson.D{{Key: "$gt", Value: 1}}), options.Find())},
	} {
		t.Run(tc.name, func(t *testing.T) {
			harness.PairTest(t, harness.TestCase{
				Name:    "LongIn_" + tc.name,
				Support: harness.DumboDBFull,
				Setup:   setup,
				Run:     tc.run,
			})
		})
	}
}
