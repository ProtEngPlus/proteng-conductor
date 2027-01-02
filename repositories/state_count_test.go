package repositories

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo/integration/mtest"
)

func TestCountByState(t *testing.T) {
	mt := mtest.New(t, mtest.NewOptions().ClientType(mtest.Mock))
	defer mt.Close()

	mt.Run("groups the collection by state", func(mt *mtest.T) {
		mt.AddMockResponses(mtest.CreateCursorResponse(0, "proteng.jobs", mtest.FirstBatch,
			bson.D{{Key: "_id", Value: "COMPLETED"}, {Key: "count", Value: int64(42)}},
			bson.D{{Key: "_id", Value: "FAILED"}, {Key: "count", Value: int64(7)}},
		))

		counts, err := countByState(mt.Coll)
		require.NoError(mt, err)
		require.Equal(mt, map[string]int64{"COMPLETED": 42, "FAILED": 7}, counts)

		pipeline := mt.GetStartedEvent().Command.Lookup("pipeline").Array()
		group := pipeline.Index(0).Value().Document().Lookup("$group").Document()
		require.Equal(mt, "$state", group.Lookup("_id").StringValue())
	})

	mt.Run("leaves out documents with no state", func(mt *mtest.T) {
		mt.AddMockResponses(mtest.CreateCursorResponse(0, "proteng.jobs", mtest.FirstBatch,
			bson.D{{Key: "_id", Value: nil}, {Key: "count", Value: int64(3)}},
			bson.D{{Key: "_id", Value: ""}, {Key: "count", Value: int64(2)}},
			bson.D{{Key: "_id", Value: "ONGOING"}, {Key: "count", Value: int64(1)}},
		))

		counts, err := countByState(mt.Coll)
		require.NoError(mt, err)
		require.Equal(mt, map[string]int64{"ONGOING": 1}, counts)
	})

	mt.Run("returns the error of a failed aggregation", func(mt *mtest.T) {
		mt.AddMockResponses(mtest.CreateCommandErrorResponse(mtest.CommandError{Code: 59, Message: "no such command"}))

		counts, err := countByState(mt.Coll)
		require.Error(mt, err)
		require.Nil(mt, counts)
	})
}
