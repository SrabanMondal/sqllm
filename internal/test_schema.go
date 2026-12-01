package main

import (
	"database/sql"

	_ "github.com/ncruces/go-sqlite3/driver"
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

	db.Exec("INSERT INTO users (id, name, email, profilepic) VALUES (1, 'Alice Johnson', 'alice@example.com', 'alice.png'), (2, 'Bob Smith', 'bob@example.com', 'bob.png'), (3, 'Carol Davis', 'carol@example.com', 'carol.png'), (4, 'David Lee', 'david@example.com', 'david.png'), (5, 'Eva Brown', 'eva@example.com', 'eva.png')")
	db.Exec("INSERT INTO media (id, url) VALUES (1, 'https://example.com/media/1.jpg'), (2, 'https://example.com/media/2.jpg'), (3, 'https://example.com/media/3.jpg'), (4, 'https://example.com/media/4.jpg'), (5, 'https://example.com/media/5.jpg')")
	db.Exec("INSERT INTO posts (id, user_id) VALUES (1, 1), (2, 2), (3, 3), (4, 4), (5, 5)")
	db.Exec("INSERT INTO users_media (user_id, media_id) VALUES (1, 1), (2, 2), (3, 3), (4, 4), (5, 5)")
}
