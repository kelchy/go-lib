package mongo

import (
	"context"
	"fmt"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// Find - function to find doc in collection, ctx can be nil
func (client Client) Find(ctx context.Context, colname string, filter map[string]interface{},
	opt map[string]interface{}) ([]bson.M, error) {
	var docs []bson.M
	e := client.FindInto(ctx, colname, filter, opt, &docs)
	return docs, e
}

// FindInto finds docs in collection and decodes all of them into out, a
// pointer to a slice (for example *[]MyStruct). It takes the same options as
// Find: skip, limit, sort and order, or sorts for several keys, and
// projection (a bson.D, bson.M or map[string]interface{}) to read only
// some fields. Absent or nil projection returns whole documents. An option of the wrong type is an
// error, not a panic. Use it over Find when the caller wants typed results
// instead of bson.M. ctx can be nil.
func (client Client) FindInto(ctx context.Context, colname string, filter map[string]interface{},
	opt map[string]interface{}, out interface{}) error {
	// select collection
	col := client.Db.Collection(colname)

	opts, e := findOptions(opt)
	if e != nil {
		return e
	}

	// fetch cursor
	cursor, e := col.Find(ctx, filter, opts)
	if e != nil {
		client.log.Error("MONGO_FIND", safeLogError("find", colname, e))
		return e
	}

	// move cursor to fetch all
	e = cursor.All(ctx, out)
	if e != nil {
		client.log.Error("MONGO_CURSOR", safeLogError("find", colname, e))
	}
	return e
}

// findOptions turns Find's option map into the driver's find options.
func findOptions(opt map[string]interface{}) (*options.FindOptionsBuilder, error) {
	opts := options.Find()
	if skip, ok, err := int64Option(opt, "skip"); err != nil {
		return nil, err
	} else if ok {
		opts.SetSkip(skip)
	}
	if limit, ok, err := int64Option(opt, "limit"); err != nil {
		return nil, err
	} else if ok {
		opts.SetLimit(limit)
	}
	if sort, ok, err := sortOption(opt); err != nil {
		return nil, err
	} else if ok {
		opts.SetSort(sort)
	}
	if projection, ok, err := projectionOption(opt); err != nil {
		return nil, err
	} else if ok {
		opts.SetProjection(projection)
	}
	return opts, nil
}

// findOneOptions turns FindOne's option map into the driver's find-one
// options: skip, sort and projection, as in findOptions.
func findOneOptions(opt map[string]interface{}) (*options.FindOneOptionsBuilder, error) {
	opts := options.FindOne()
	if skip, ok, err := int64Option(opt, "skip"); err != nil {
		return nil, err
	} else if ok {
		opts.SetSkip(skip)
	}
	if sort, ok, err := sortOption(opt); err != nil {
		return nil, err
	} else if ok {
		opts.SetSort(sort)
	}
	if projection, ok, err := projectionOption(opt); err != nil {
		return nil, err
	} else if ok {
		opts.SetProjection(projection)
	}
	return opts, nil
}

// int64Option reads an int64 option. Absent or nil is not set; any other
// type is an error rather than a panic.
func int64Option(opt map[string]interface{}, name string) (int64, bool, error) {
	if opt[name] == nil {
		return 0, false, nil
	}
	value, ok := opt[name].(int64)
	if !ok {
		return 0, false, fmt.Errorf("mongo: option %q must be int64, got %T", name, opt[name])
	}
	return value, true, nil
}

// projectionOption reads the projection from an option map: a bson.D,
// bson.M or plain map[string]interface{} such as {"secret": 0} (bson.M is a
// named type, so a plain map literal is not one). Absent or nil means whole
// documents; any other type is an error rather than a panic.
func projectionOption(opt map[string]interface{}) (interface{}, bool, error) {
	switch projection := opt["projection"].(type) {
	case nil:
		return nil, false, nil
	case bson.D, bson.M, map[string]interface{}:
		return projection, true, nil
	default:
		return nil, false, fmt.Errorf("mongo: option %q must be bson.D, bson.M or map[string]interface{}, got %T", "projection", opt["projection"])
	}
}

// sortOption reads the sort from an option map: "sorts" is an ordered list of
// keys (a bson.D such as {{"created_at", 1}, {"_id", 1}}, used for ties), else
// "sort" and "order" for a single key. "sorts" wins when both are set. An
// option of the wrong type is an error rather than a panic.
func sortOption(opt map[string]interface{}) (bson.D, bool, error) {
	if opt["sorts"] != nil {
		sorts, ok := opt["sorts"].(bson.D)
		if !ok {
			return nil, false, fmt.Errorf("mongo: option %q must be bson.D, got %T", "sorts", opt["sorts"])
		}
		if len(sorts) > 0 {
			return sorts, true, nil
		}
	}
	if opt["sort"] != nil && opt["order"] != nil {
		field, ok := opt["sort"].(string)
		if !ok {
			return nil, false, fmt.Errorf("mongo: option %q must be string, got %T", "sort", opt["sort"])
		}
		order, _, err := int64Option(opt, "order")
		if err != nil {
			return nil, false, err
		}
		return bson.D{{Key: field, Value: order}}, true, nil
	}
	return nil, false, nil
}

// FindOne - function to find first encountered doc in collection, ctx can be
// nil. Options: skip, sort and order, or sorts, and projection (a bson.D,
// bson.M or map[string]interface{}) to read only some fields; absent or nil
// projection returns the whole document. An option of the wrong type is an error, not a panic.
func (client Client) FindOne(ctx context.Context, colname string,
	filter map[string]interface{}, opt map[string]interface{}) (*SingleResult, error) {
	// select collection
	col := client.Db.Collection(colname)

	// handle options
	opts, err := findOneOptions(opt)
	if err != nil {
		return nil, err
	}

	// fetch doc
	doc := col.FindOne(ctx, filter, opts)
	if doc.Err() != nil {
		// a miss is returned as ErrNoDocuments but not logged
		if !expected(doc.Err()) {
			client.log.Error("MONGO_FINDONE", safeLogError("findOne", colname, doc.Err()))
		}
		return nil, doc.Err()
	}

	return NewSingleResult(doc), nil
}

// CountDocuments counts the docs in collection that match filter. Pass
// options.Count().SetLimit(1) to only check whether any doc matches.
func (client Client) CountDocuments(ctx context.Context, colname string, filter interface{},
	opts ...options.Lister[options.CountOptions]) (int64, error) {
	n, err := client.Db.Collection(colname).CountDocuments(ctx, filter, opts...)
	if err != nil {
		client.log.Error("MONGO_COUNTDOCUMENTS", safeLogError("countDocuments", colname, err))
	}
	return n, err
}

// Aggregate - function to aggregate docs in collection, ctx can be nil
func (client Client) Aggregate(ctx context.Context, colname string, pipeline []interface{}) ([]bson.M, error) {
	// select collection
	col := client.Db.Collection(colname)

	var e error
	var docs []bson.M

	// fetch cursor
	cursor, e := col.Aggregate(ctx, pipeline)
	if e != nil {
		client.log.Error("MONGO_AGGREGATE", safeLogError("aggregate", colname, e))
		return docs, e
	}

	// move cursor to fetch all
	e = cursor.All(ctx, &docs)
	if e != nil {
		client.log.Error("MONGO_AGGREGATE_CURSOR", safeLogError("aggregate", colname, e))
		return docs, e
	}

	return docs, e
}
