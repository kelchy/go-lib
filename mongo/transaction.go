package mongo

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/kelchy/go-lib/common"
	"github.com/kelchy/go-lib/log"
	"go.mongodb.org/mongo-driver/v2/mongo"
)

/*
	***** Transaction is only supported on mongo 4.0 and above *****
	generic function to perform transaction. this function should support all kind of operations(update, insert, delete,
	etc) and arbitrary number of times in specified order. the argument is an array and will be executed in order.
	each action will be a map and depending on the action, there will be key-value pairs that is only required by that action.
	standard keys:
		1. operation: the name of the action such as updateOne etc. List of operations is in the constant file
		2. collection: the collection to perform the action
	remaining keys will follow the namings of the arguments of the respective method. for exmaple:
		to perform update one, the params are:
		UpdateOne(sessCtx context.Context, timeout int, colname string, filter interface{}, update interface{})
		so we should pass below object where the value for 'filter' in the object below will be the 'filter' argument in
		the above method and the value for 'update' in the object below will be the 'update' argument in the above method
		{
			"operation": updateOne,
			"collection": CollectionName,
			"filter": map[string]interface{}{
				"product": "PRD6",
			},
			"update" : map[string]interface{}{
				"$set": map[string]interface{}{
					"price": 100,
				},
			},
		},

	as of now, only these operations are supported:
		1. updateOne
		2. insertOne
		3. insertMany
		4. updateMany
*/

// Transaction - creates a transaction
func (client Client) Transaction(actions []map[string]interface{}, timeout int) (interface{}, error) {
	// validate operations first
	for _, action := range actions {
		if !common.SliceHasString(Operations, action["operation"].(string)) {
			return nil, errors.New("Unknown operation - " + action["operation"].(string))
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(timeout)*time.Second)
	defer cancel()

	sess, err := client.Connection.StartSession()
	if err != nil {
		client.log.Error("MONGO_TRANSACTION", err)
		return nil, err
	}
	defer sess.EndSession(ctx)

	// Suppress the write methods' raw-error logs only inside this transaction.
	// Keep the original logger for the safe transaction diagnostics below.
	writer := client
	writer.log, _ = log.New("empty")

	result := []interface{}{}

	_, err = sess.WithTransaction(ctx, func(sessCtx context.Context) (interface{}, error) {
		// Define all transactions here
		for _, action := range actions {
			collection, _ := action["collection"].(string)
			switch action["operation"] {
			case "updateOne":
				// keys used in action object: filter, update
				count, err := writer.UpdateOne(sessCtx, collection, action["filter"], action["update"], nil)
				if err != nil {
					client.log.Error("MONGO_TRANSACTION_UPDATEONE", fmt.Errorf("operation=%s collection=%s error=%s", action["operation"], collection, transactionErrorType(err)))
					// Use context.Background() to ensure that the commit can complete successfully even if the context passed to
					// mongo.WithSession is changed to have a timeout.
					_ = sess.AbortTransaction(context.Background())
					return nil, err
				}
				result = append(result, map[string]interface{}{
					"operation":    "updateOne",
					"updatedCount": count,
				})
			case "updateMany":
				// keys used in action object: filter, update
				count, err := writer.UpdateMany(sessCtx, collection, action["filter"], action["update"])
				if err != nil {
					client.log.Error("MONGO_TRANSACTION_UPDATEMANY", fmt.Errorf("operation=%s collection=%s error=%s", action["operation"], collection, transactionErrorType(err)))
					// Use context.Background() to ensure that the commit can complete successfully even if the context passed to
					// mongo.WithSession is changed to have a timeout.
					_ = sess.AbortTransaction(context.Background())
					return nil, err
				}
				result = append(result, map[string]interface{}{
					"operation":    "updateMany",
					"updatedCount": count,
				})
			case "insertOne":
				// keys used in action object: doc
				id, err := writer.InsertOne(sessCtx, collection, action["doc"])
				if err != nil {
					client.log.Error("MONGO_TRANSACTION_INSERTONE", fmt.Errorf("operation=%s collection=%s error=%s", action["operation"], collection, transactionErrorType(err)))
					// Use context.Background() to ensure that the commit can complete successfully even if the context passed to
					// mongo.WithSession is changed to have a timeout.
					_ = sess.AbortTransaction(context.Background())
					return nil, err
				}
				result = append(result, map[string]interface{}{
					"operation":  "insertOne",
					"insertedId": id,
				})
			case "insertMany":
				// keys used in action object: ordered, docs
				ordered, _ := action["ordered"].(bool)
				docs, _ := action["docs"].([]interface{})
				count, ids, err := writer.InsertMany(sessCtx, collection, docs, ordered)
				if err != nil {
					client.log.Error("MONGO_TRANSACTION_INSERTMANY", fmt.Errorf("operation=%s collection=%s error=%s", action["operation"], collection, transactionErrorType(err)))
					// Use context.Background() to ensure that the commit can complete successfully even if the context passed to
					// mongo.WithSession is changed to have a timeout.
					_ = sess.AbortTransaction(context.Background())
					return nil, err
				}
				result = append(result, map[string]interface{}{
					"operation":     "insertMany",
					"insertedCount": count,
					"insertIds":     ids,
				})
			}
		}
		return nil, nil
	})

	return result, err
}

// transactionErrorType reads only codes and fixed classifications, never error
// messages, documents, write requests or server-provided code names.
func transactionErrorType(err error) string {
	switch {
	case errors.Is(err, context.Canceled):
		return "canceled"
	case mongo.IsTimeout(err):
		return "timeout"
	case mongo.IsNetworkError(err):
		return "network"
	}
	var write mongo.WriteException
	if errors.As(err, &write) {
		if len(write.WriteErrors) > 0 {
			return strconv.Itoa(write.WriteErrors[0].Code)
		}
		if write.WriteConcernError != nil {
			return strconv.Itoa(write.WriteConcernError.Code)
		}
		return "write"
	}
	var bulk mongo.BulkWriteException
	if errors.As(err, &bulk) {
		if len(bulk.WriteErrors) > 0 {
			return strconv.Itoa(bulk.WriteErrors[0].Code)
		}
		if bulk.WriteConcernError != nil {
			return strconv.Itoa(bulk.WriteConcernError.Code)
		}
		return "write"
	}
	var command mongo.CommandError
	if errors.As(err, &command) {
		return strconv.FormatInt(int64(command.Code), 10)
	}
	return "unknown"
}
