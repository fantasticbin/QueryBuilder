package main

import (
	"context"
	"errors"
	"fmt"
	"log"

	builder "github.com/fantasticbin/QueryBuilder/v2"
	"github.com/fantasticbin/QueryBuilder/v2/examples/internal/demo"
	"gorm.io/gorm"
)

func main() {
	db, err := demo.Open()
	if err != nil {
		log.Fatal(err)
	}

	ctx := context.Background()
	data := builder.NewDBProxyWithAdapters(builder.NewGormAdapter(db))

	fmt.Println("== OpenCursor: Next / Item + Total + CursorValues ==")
	itemBuilder := builder.NewGormBuilder[demo.User](data)
	itemBuilder.SetFilter(func(db *gorm.DB) *gorm.DB {
		return db.Where("status = ?", 1)
	}).SetCursorField("id").
		SetLimit(2).
		SetNeedPagination(false).
		SetNeedTotal(true)

	cur, err := itemBuilder.OpenCursor(ctx)
	if err != nil {
		log.Fatal(err)
	}
	defer func() { _ = cur.Close() }()

	for cur.Next() {
		u := cur.Item()
		fmt.Printf("  id=%d name=%s (total=%d, batch_cursor=%v)\n", u.ID, u.Name, cur.Total(), cur.CursorValues())
	}
	if err := cur.Err(); err != nil {
		log.Fatal(err)
	}
	fmt.Printf("EOF high-water cursor=%v total=%d\n", cur.CursorValues(), cur.Total())

	fmt.Println("== OpenCursor: NextBatch / Batch + resume from CursorValues ==")
	batchBuilder := builder.NewGormBuilder[demo.User](data)
	batchBuilder.SetFilter(func(db *gorm.DB) *gorm.DB {
		return db.Where("status = ?", 1)
	}).SetCursorField("id").
		SetLimit(2).
		SetNeedPagination(false).
		SetNeedTotal(false)

	firstCur, err := batchBuilder.OpenCursor(ctx)
	if err != nil {
		log.Fatal(err)
	}
	var checkpoint []any
	if firstCur.NextBatch() {
		fmt.Printf("  batch 1 size=%d cursor=%v\n", len(firstCur.Batch()), firstCur.CursorValues())
		checkpoint = firstCur.CursorValues()
	}
	if err := firstCur.Err(); err != nil {
		log.Fatal(err)
	}
	if err := firstCur.Close(); err != nil {
		log.Fatal(err)
	}

	// 从断点续查剩余批次（因为 firstCur 已 Close，可安全复用同一构建器）
	batchBuilder.SetCursorValue(checkpoint...)
	resumeCur, err := batchBuilder.OpenCursor(ctx)
	if err != nil {
		log.Fatal(err)
	}
	defer func() { _ = resumeCur.Close() }()

	batchNo := 2
	for resumeCur.NextBatch() {
		ids := make([]uint32, 0, len(resumeCur.Batch()))
		for _, u := range resumeCur.Batch() {
			ids = append(ids, u.ID)
		}
		fmt.Printf("  batch %d ids=%v cursor=%v\n", batchNo, ids, resumeCur.CursorValues())
		batchNo++
	}
	if err := resumeCur.Err(); err != nil {
		log.Fatal(err)
	}

	fmt.Println("== List.OpenCursor: two-cursor lockstep merge join ==")
	userList := builder.NewListWithData[demo.User](builder.Gorm, data)
	userList.SetScope(builder.NewGormScope[demo.User](
		func(db *gorm.DB) *gorm.DB { return db.Where("status = ?", 1) },
		nil,
	))
	orderList := builder.NewListWithData[demo.Order](builder.Gorm, data)
	orderList.SetScope(builder.NewGormScope[demo.Order](
		func(db *gorm.DB) *gorm.DB { return db.Where("status = ?", "paid") },
		nil,
	))

	userCur, err := userList.OpenCursor(ctx,
		builder.WithCursorField("id"),
		builder.WithLimit(2),
		builder.WithNeedPagination(false),
		builder.WithNeedTotal(false),
	)
	if err != nil {
		log.Fatal(err)
	}
	defer func() { _ = userCur.Close() }()

	orderCur, err := orderList.OpenCursor(ctx,
		builder.WithCursorField("customer_id", "id"),
		builder.WithLimit(2),
		builder.WithNeedPagination(false),
		builder.WithNeedTotal(false),
	)
	if err != nil {
		log.Fatal(err)
	}
	defer func() { _ = orderCur.Close() }()

	hasUser, hasOrder := userCur.Next(), orderCur.Next()
	for hasUser && hasOrder {
		u := userCur.Item()
		o := orderCur.Item()
		switch {
		case uint64(u.ID) == o.CustomerID:
			fmt.Printf("  match user=%s(id=%d) order_id=%d amount=%.1f\n", u.Name, u.ID, o.ID, o.Amount)
			hasOrder = orderCur.Next()
		case uint64(u.ID) < o.CustomerID:
			hasUser = userCur.Next()
		default:
			hasOrder = orderCur.Next()
		}
	}
	if err := errors.Join(userCur.Err(), orderCur.Err()); err != nil {
		log.Fatal(err)
	}

	fmt.Println("== Active cursor guard (ErrCursorAlreadyActive) ==")
	guardBuilder := builder.NewGormBuilder[demo.User](data)
	guardBuilder.SetCursorField("id").SetLimit(2).SetNeedPagination(false)
	activeCur, err := guardBuilder.OpenCursor(ctx)
	if err != nil {
		log.Fatal(err)
	}
	_, dupErr := guardBuilder.OpenCursor(ctx)
	_, listErr := guardBuilder.QueryList(ctx)
	fmt.Printf("  duplicate OpenCursor is ErrCursorAlreadyActive=%v\n", errors.Is(dupErr, builder.ErrCursorAlreadyActive))
	fmt.Printf("  interleaved QueryList is ErrCursorAlreadyActive=%v\n", errors.Is(listErr, builder.ErrCursorAlreadyActive))
	_ = activeCur.Close()

	reused, err := guardBuilder.QueryList(ctx)
	if err != nil {
		log.Fatal(err)
	}
	fmt.Printf("  after Close(), QueryList succeeded with %d items\n", len(reused.Items))
}
