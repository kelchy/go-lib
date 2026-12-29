package mongo

import (
	"bytes"
	"context"
	"io"
	"os"
	"path"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// this is to add functionality to use mongodb's gridfs - store files in mongodb

// TODO: add functions for search, put, delete

// FSlist - function to fetch the list of files together with its metadata
func (client Client) FSlist(transactionCtx context.Context, filter bson.M, sort string, order int64, skip int64,
	limit int64) ([]bson.M, error) {
	var e error

	// gridfs uses fs.files and fs.chunks as name of collection
	files, e := client.Find(transactionCtx, "fs.files", filter, bson.M{
		"sort":  sort,
		"order": order,
		"skip":  skip,
		"limit": limit,
	})
	if e != nil {
		client.log.Error("MONGO_FSLIST", safeLogError("fsList", "fs.files", e))
		return files, e
	}
	return files, e
}

// FSset - function to upload the actual file content
func (client Client) FSset(filename string) (int, error) {
	ctx := context.Background()
	var e error

	// initialize bucket
	bucket := client.Db.GridFSBucket()

	file := path.Base(filename)
	data, e := os.ReadFile(filename)
	if e != nil {
		client.log.Error("MONGO_FSSET_READ", safeLogError("fsSetRead", "", e))
		return -1, e
	}

	uploadOpts := options.GridFSUpload().SetChunkSizeBytes(1024 * 256) // Mongo default
	uploadStream, e := bucket.OpenUploadStream(ctx, file, uploadOpts)
	if e != nil {
		client.log.Error("MONGO_FSSET_OPEN", safeLogError("fsSetOpen", "", e))
		return -1, e
	}
	filesize, e := uploadStream.Write(data)
	if e != nil {
		_ = uploadStream.Close()
		client.log.Error("MONGO_FSSET_UPLOAD", safeLogError("fsSetUpload", "fs.chunks", e))
		return -1, e
	}
	if e = uploadStream.Close(); e != nil {
		client.log.Error("MONGO_FSSET_CLOSE", safeLogError("fsSetClose", "", e))
		return -1, e
	}
	return filesize, e
}

// FSget - function to fetch the actual file content
func (client Client) FSget(filename string) (io.ReadSeeker, error) {
	var buf bytes.Buffer
	var f []byte
	var rs io.ReadSeeker
	var e error

	ctx := context.Background()

	// initialize bucket
	bucket := client.Db.GridFSBucket()

	// fetch stream and store into a buffer
	_, e = bucket.DownloadToStreamByName(ctx, filename, &buf)
	if e != nil {
		client.log.Error("MONGO_FSGET_DLOAD", safeLogError("fsGet", "", e))
		return nil, e
	}

	// take the whole file from the buffer for now. until native driver can support seek
	// TODO: this is dangerous
	f = buf.Bytes()

	// convert to io.ReadSeeker
	rs = bytes.NewReader(f)

	return rs, e
}
