package main

import (
	"database/sql"

	_ "github.com/mattn/go-sqlite3"
)

func main() {
	db, err := sql.Open("sqlite3", "test_schema.db")
	if err != nil {
		panic(err)
	}
	defer db.Close()
	
	db.Exec("DROP TABLE IF EXISTS users_media")
	db.Exec("DROP TABLE IF EXISTS posts")
	db.Exec("DROP TABLE IF EXISTS media")
	db.Exec("DROP TABLE IF EXISTS users")

	db.Exec("CREATE TABLE users (id INT PRIMARY KEY, name TEXT, email TEXT, profilepic TEXT)")
	db.Exec("CREATE TABLE media (id INT PRIMARY KEY, url TEXT)")
	db.Exec("CREATE TABLE posts (id INT, user_id INT, FOREIGN KEY(user_id) REFERENCES users(id))")
	db.Exec("CREATE TABLE users_media (user_id INT, media_id INT, FOREIGN KEY(user_id) REFERENCES users(id), FOREIGN KEY(media_id) REFERENCES media(id))")
}
