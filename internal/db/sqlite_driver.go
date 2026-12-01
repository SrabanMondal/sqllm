package db

// Registers the pure-Go SQLite driver under the name "sqlite3" for the whole
// program, so no C compiler (cgo) is needed to build sqllm.
import _ "github.com/ncruces/go-sqlite3/driver"
