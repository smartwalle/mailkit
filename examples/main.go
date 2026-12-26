package main

import (
	"log"

	"context"

	"github.com/smartwalle/dotenv"
	"github.com/smartwalle/mailkit"
)

func main() {
	var env, err = dotenv.Load()
	if err != nil {
		log.Fatal(err)
	}

	var client = mailkit.NewClient(
		env.Get("HOST"),
		env.Get("PORT"),
		env.Get("USERNAME"),
		env.Get("PASSWORD"),
		mailkit.WithMaxIdle(1),
		mailkit.WithMaxActive(1),
	)

	var m = mailkit.NewHTMLMessage("Title", "<a href='https://www.google.com'>你好啊，好久不见</a>")
	m.From = "Yang<smartwalle@163.com>"
	m.To = []string{"917996695@qq.com"}

	for i := 0; i < 1; i++ {
		log.Println(i, client.Send(context.Background(), m))
	}
	_ = client.Close()
}
