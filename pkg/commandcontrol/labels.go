package commandcontrol

// MongoOperationLabel exposes only known command names. A calculated BSON key
// may contain a value read from the database.
func MongoOperationLabel(name string) string {
	switch name {
	case "find", "aggregate", "insert", "update", "delete", "getMore", "killCursors",
		"startSession", "endSession", "startTransaction", "commitTransaction", "abortTransaction",
		"distinct", "count", "findAndModify", "create", "drop", "dropDatabase",
		"renameCollection", "createIndexes", "dropIndexes", "listIndexes", "listCollections",
		"listDatabases", "validate", "collStats", "dbStats", "ping", "explain":
		return name
	default:
		return "MongoDB command"
	}
}
