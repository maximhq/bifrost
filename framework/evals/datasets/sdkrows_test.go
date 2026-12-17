package datasets

import (
	"context"
	"strings"
	"testing"

	"github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/evals"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// sdkRow builds an SDK row with an input and an expected output.
func sdkRow(id, input, expected string) SDKRow {
	return SDKRow{ID: id, Cells: map[string]string{"input": input, "expected_output": expected}}
}

// A row an SDK sends again with its id replaces the row written before, in the draft and across
// a saved version, and a saved version keeps reading the cells it saved. A row without an id is
// always appended, and two rows with one id in a call are written once, with the later cells.
func TestServicePutSDKRowsReplacesARowSentAgainByItsID(t *testing.T) {
	ctx := context.Background()
	svc := newTestService(t, nil)
	view, err := svc.Create(ctx, DatasetInput{Name: "sdk", Template: "qa"})
	require.NoError(t, err)
	input := columnID(t, view, "input")
	expected := columnID(t, view, "expected_output")

	first, err := svc.PutSDKRows(ctx, view.ID, []SDKRow{sdkRow("rec-1", "q1", "a1"), sdkRow("rec-2", "q2", "a2"), sdkRow("", "q3", "a3")}, "sdk")
	require.NoError(t, err)
	require.Len(t, first.Rows, 3)
	assert.Equal(t, "q1", first.Rows[0].Cells[input], "rows come back in the order they were sent")
	assert.Equal(t, "q3", first.Rows[2].Cells[input])

	again, err := svc.PutSDKRows(ctx, view.ID, []SDKRow{sdkRow("rec-1", "q1", "a1 again"), sdkRow("", "q3", "a3")}, "sdk")
	require.NoError(t, err)
	require.Len(t, again.Rows, 2)
	assert.Equal(t, first.Rows[0].RowID, again.Rows[0].RowID, "a known id keeps its row")
	assert.Equal(t, "a1 again", again.Rows[0].Cells[expected])
	assert.NotEqual(t, first.Rows[2].RowID, again.Rows[1].RowID, "a row without an id is appended")

	page, err := svc.Rows(ctx, view.ID, RowQuery{})
	require.NoError(t, err)
	assert.EqualValues(t, 4, page.Total)

	saved, err := svc.SaveVersion(ctx, view.ID, "v1", "", "tester")
	require.NoError(t, err)
	replaced, err := svc.PutSDKRows(ctx, view.ID, []SDKRow{sdkRow("rec-2", "q2", "first"), sdkRow("rec-2", "q2", "second")}, "sdk")
	require.NoError(t, err)
	require.Len(t, replaced.Rows, 1, "two rows with one id in a call are written once")
	assert.Equal(t, first.Rows[1].RowID, replaced.Rows[0].RowID, "a row a saved version holds keeps its id")
	assert.Equal(t, "second", replaced.Rows[0].Cells[expected], "the later row's cells win")

	page, err = svc.Rows(ctx, view.ID, RowQuery{})
	require.NoError(t, err)
	assert.EqualValues(t, 4, page.Total)
	old, err := svc.Rows(ctx, view.ID, RowQuery{Version: saved.Number})
	require.NoError(t, err)
	var savedRow *tables.TableEvalDatasetRow
	for i := range old.Rows {
		if old.Rows[i].RowID == first.Rows[1].RowID {
			savedRow = &old.Rows[i]
		}
	}
	require.NotNil(t, savedRow, "the saved version lists the replaced row")
	assert.Equal(t, "a2", savedRow.Cells[expected], "the saved version reads the cells it saved")

	// The replaced row's id is still known after a restore brings the old record back.
	_, err = svc.SaveVersion(ctx, view.ID, "v2", "", "tester")
	require.NoError(t, err)
	_, err = svc.Restore(ctx, view.ID, saved.Number, "tester")
	require.NoError(t, err)
	restored, err := svc.PutSDKRows(ctx, view.ID, []SDKRow{sdkRow("rec-2", "q2", "after restore")}, "sdk")
	require.NoError(t, err)
	assert.Equal(t, first.Rows[1].RowID, restored.Rows[0].RowID)
	page, err = svc.Rows(ctx, view.ID, RowQuery{})
	require.NoError(t, err)
	assert.EqualValues(t, 4, page.Total)
}

// The JSON values an SDK keeps beside its cells are stored by column ID and come back with the
// row; a dashboard edit carries them to the row's new record, and a value that is not JSON is
// refused.
func TestServicePutSDKRowsKeepsTheSDKValues(t *testing.T) {
	ctx := context.Background()
	svc := newTestService(t, nil)
	view, err := svc.Create(ctx, DatasetInput{Name: "typed", Template: "qa"})
	require.NoError(t, err)
	input := columnID(t, view, "input")

	row := sdkRow("rec-1", "42", "")
	row.Values = map[string]string{"input": "42"}
	written, err := svc.PutSDKRows(ctx, view.ID, []SDKRow{row}, "sdk")
	require.NoError(t, err)
	assert.JSONEq(t, "42", string(SDKValues(&written.Rows[0])[input]))

	_, err = svc.SaveVersion(ctx, view.ID, "v1", "", "tester")
	require.NoError(t, err)
	_, err = svc.UpdateRow(ctx, view.ID, written.Rows[0].RowID, map[string]string{"expected_output": "x"}, "tester")
	require.NoError(t, err)
	page, err := svc.Rows(ctx, view.ID, RowQuery{})
	require.NoError(t, err)
	require.Len(t, page.Rows, 1)
	assert.JSONEq(t, "42", string(SDKValues(&page.Rows[0])[input]), "an edit keeps the SDK values beside the cells")

	bad := sdkRow("rec-2", "q", "")
	bad.Values = map[string]string{"input": "not json"}
	_, err = svc.PutSDKRows(ctx, view.ID, []SDKRow{bad}, "sdk")
	require.Error(t, err)
}

// A row an SDK sent without an id is addressable by the id the dataset gave it: sending that id
// again replaces the row instead of appending another.
func TestServicePutSDKRowsFindsARowSentWithoutAnIDByItsRowID(t *testing.T) {
	ctx := context.Background()
	svc := newTestService(t, nil)
	view, err := svc.Create(ctx, DatasetInput{Name: "anonymous", Template: "qa"})
	require.NoError(t, err)
	expected := columnID(t, view, "expected_output")

	first, err := svc.PutSDKRows(ctx, view.ID, []SDKRow{sdkRow("", "q1", "a1")}, "sdk")
	require.NoError(t, err)
	require.Len(t, first.Rows, 1)

	again, err := svc.PutSDKRows(ctx, view.ID, []SDKRow{sdkRow(first.Rows[0].RowID, "q1", "a1 again")}, "sdk")
	require.NoError(t, err)
	require.Len(t, again.Rows, 1)
	assert.Equal(t, first.Rows[0].RowID, again.Rows[0].RowID)
	assert.Equal(t, "a1 again", again.Rows[0].Cells[expected])
	page, err := svc.Rows(ctx, view.ID, RowQuery{})
	require.NoError(t, err)
	assert.EqualValues(t, 1, page.Total, "the row was replaced, not appended again")
}

// An SDK row id longer than the column that stores it is refused as invalid, while an id of exactly
// the longest length and a row with no id are written.
func TestServicePutSDKRowsRejectsAnOverlongRowID(t *testing.T) {
	ctx := context.Background()
	svc := newTestService(t, nil)
	view, err := svc.Create(ctx, DatasetInput{Name: "long", Template: "qa"})
	require.NoError(t, err)

	_, err = svc.PutSDKRows(ctx, view.ID, []SDKRow{sdkRow(strings.Repeat("a", MaxSDKRowIDLength+1), "q", "a")}, "sdk")
	var refused *evals.InvalidError
	require.ErrorAs(t, err, &refused)
	_, err = svc.PutSDKRows(ctx, view.ID, []SDKRow{sdkRow(strings.Repeat("a", MaxSDKRowIDLength), "q", "a")}, "sdk")
	require.NoError(t, err)
	_, err = svc.PutSDKRows(ctx, view.ID, []SDKRow{sdkRow("", "q", "a")}, "sdk")
	require.NoError(t, err)
}

// Rows written with required column roles are refused when a column was retyped or renamed after the
// caller checked it, and nothing is written; the same rows are written once the roles hold.
func TestPutSDKRowsRefusesAColumnRetypedSinceTheCheck(t *testing.T) {
	ctx := context.Background()
	svc := newTestService(t, nil)
	view, err := svc.Create(ctx, DatasetInput{Name: "roles", Template: "qa"})
	require.NoError(t, err)
	roles := []ColumnSpec{{Name: "input", Type: ColumnInput}, {Name: "expected_output", Type: ColumnExpectedOutput}}

	_, err = svc.PutSDKRows(ctx, view.ID, []SDKRow{sdkRow("rec-1", "q", "a")}, "sdk", roles...)
	require.NoError(t, err, "columns with the required roles take the row")

	_, err = svc.UpdateColumn(ctx, view.ID, columnID(t, view, "expected_output"), ColumnSpec{Name: "expected_output", Type: ColumnOutput}, "tester")
	require.NoError(t, err)
	_, err = svc.PutSDKRows(ctx, view.ID, []SDKRow{sdkRow("rec-2", "q", "a")}, "sdk", roles...)
	var refused *evals.InvalidError
	require.ErrorAs(t, err, &refused)
	page, err := svc.Rows(ctx, view.ID, RowQuery{})
	require.NoError(t, err)
	assert.EqualValues(t, 1, page.Total, "the refused row was not written")

	_, err = svc.UpdateColumn(ctx, view.ID, columnID(t, view, "input"), ColumnSpec{Name: "question", Type: ColumnInput}, "tester")
	require.NoError(t, err)
	_, err = svc.PutSDKRows(ctx, view.ID, []SDKRow{{ID: "rec-3", Cells: map[string]string{"question": "q"}}}, "sdk", ColumnSpec{Name: "input", Type: ColumnInput})
	require.ErrorAs(t, err, &refused, "a renamed column no longer has the required name")
}

// A row added outside the SDK routes has no SDK id and is listed under its row id, so sending that
// id replaces the row instead of appending a second one.
func TestServicePutSDKRowsFindsARowAddedWithoutAnSDKIDByItsRowID(t *testing.T) {
	ctx := context.Background()
	svc := newTestService(t, nil)
	view, err := svc.Create(ctx, DatasetInput{Name: "dashboard", Template: "qa"})
	require.NoError(t, err)
	expected := columnID(t, view, "expected_output")

	added, err := svc.AddRows(ctx, view.ID, []map[string]string{{"input": "q1", "expected_output": "a1"}}, "", "tester")
	require.NoError(t, err)
	require.Len(t, added.Rows, 1)
	require.Nil(t, added.Rows[0].SDKRowID)

	again, err := svc.PutSDKRows(ctx, view.ID, []SDKRow{sdkRow(added.Rows[0].RowID, "q1", "a1 edited")}, "sdk")
	require.NoError(t, err)
	require.Len(t, again.Rows, 1)
	assert.Equal(t, added.Rows[0].RowID, again.Rows[0].RowID)
	assert.Equal(t, "a1 edited", again.Rows[0].Cells[expected])
	page, err := svc.Rows(ctx, view.ID, RowQuery{})
	require.NoError(t, err)
	assert.EqualValues(t, 1, page.Total, "the dashboard row was replaced, not appended to")
}

// Rows an SDK deletes by its own id leave the current rows and stay in a saved version; an unknown
// id is skipped and a row added without an SDK id is found by its row id.
func TestServiceDeleteSDKRowsRemovesTheNamedRows(t *testing.T) {
	ctx := context.Background()
	svc := newTestService(t, nil)
	view, err := svc.Create(ctx, DatasetInput{Name: "deletes", Template: "qa"})
	require.NoError(t, err)
	_, err = svc.PutSDKRows(ctx, view.ID, []SDKRow{sdkRow("rec-1", "q1", "a1"), sdkRow("rec-2", "q2", "a2")}, "sdk")
	require.NoError(t, err)
	added, err := svc.AddRows(ctx, view.ID, []map[string]string{{"input": "q3", "expected_output": "a3"}}, "", "tester")
	require.NoError(t, err)
	saved, err := svc.SaveVersion(ctx, view.ID, "v1", "", "tester")
	require.NoError(t, err)

	result, err := svc.DeleteSDKRows(ctx, view.ID, []string{"rec-1", "unknown", added.Rows[0].RowID}, "sdk")
	require.NoError(t, err)
	assert.EqualValues(t, 2, result.Count, "only the rows that exist are counted")
	page, err := svc.Rows(ctx, view.ID, RowQuery{})
	require.NoError(t, err)
	require.EqualValues(t, 1, page.Total)
	input := columnID(t, view, "input")
	assert.Equal(t, "q2", page.Rows[0].Cells[input])
	old, err := svc.Rows(ctx, view.ID, RowQuery{Version: saved.Number})
	require.NoError(t, err)
	assert.EqualValues(t, 3, old.Total, "the saved version keeps the deleted rows")

	again, err := svc.PutSDKRows(ctx, view.ID, []SDKRow{sdkRow("rec-1", "q1 back", "a1")}, "sdk")
	require.NoError(t, err)
	require.Len(t, again.Rows, 1, "a deleted id can be written again")
}

// A flush sent again with the cells and SDK values a row already holds writes nothing and records
// no edit, so a retried flush cannot push the draft towards an autosave. A change that only the SDK
// values show, such as 42 sent as "42", is still saved.
func TestServicePutSDKRowsIgnoresAnUnchangedRetry(t *testing.T) {
	ctx := context.Background()
	svc := newTestService(t, nil)
	view, err := svc.Create(ctx, DatasetInput{Name: "retry", Template: "qa"})
	require.NoError(t, err)
	input := columnID(t, view, "input")

	number := sdkRow("rec-1", "42", "a")
	number.Values = map[string]string{"input": "42"}
	first, err := svc.PutSDKRows(ctx, view.ID, []SDKRow{number, sdkRow("rec-2", "q2", "a2")}, "sdk")
	require.NoError(t, err)
	_, err = svc.SaveVersion(ctx, view.ID, "v1", "", "tester")
	require.NoError(t, err)

	again, err := svc.PutSDKRows(ctx, view.ID, []SDKRow{number, sdkRow("rec-2", "q2", "a2")}, "sdk")
	require.NoError(t, err)
	require.Len(t, again.Rows, 2)
	assert.Equal(t, first.Rows[0].ID, again.Rows[0].ID, "an identical row keeps its record")
	assert.Equal(t, first.Rows[1].ID, again.Rows[1].ID)
	got, err := svc.Get(ctx, view.ID)
	require.NoError(t, err)
	assert.Zero(t, got.DraftChanges, "an identical retry records no edit")

	text := sdkRow("rec-1", "42", "a")
	text.Values = map[string]string{"input": `"42"`}
	changed, err := svc.PutSDKRows(ctx, view.ID, []SDKRow{text}, "sdk")
	require.NoError(t, err)
	assert.JSONEq(t, `"42"`, string(SDKValues(&changed.Rows[0])[input]))
	got, err = svc.Get(ctx, view.ID)
	require.NoError(t, err)
	assert.NotZero(t, got.DraftChanges, "a change only the SDK values show is saved")
}

// A row an SDK sends again is not an edit after the dataset's columns were reordered: its cells are
// the same whatever order they are written in. The write reports only the rows it changed.
func TestServicePutSDKRowsIgnoresAnUnchangedRetryAfterAColumnReorder(t *testing.T) {
	ctx := context.Background()
	svc := newTestService(t, nil)
	view, err := svc.Create(ctx, DatasetInput{Name: "reorder", Template: "qa"})
	require.NoError(t, err)
	rows := []SDKRow{sdkRow("rec-1", "q1", "a1"), sdkRow("rec-2", "q2", "a2")}

	first, err := svc.PutSDKRows(ctx, view.ID, rows, "sdk")
	require.NoError(t, err)
	assert.EqualValues(t, 2, first.Count, "both rows are new")
	_, err = svc.SaveVersion(ctx, view.ID, "v1", "", "tester")
	require.NoError(t, err)

	order := make([]string, 0, len(view.Columns))
	for i := len(view.Columns) - 1; i >= 0; i-- {
		order = append(order, view.Columns[i].ID)
	}
	require.NoError(t, svc.ReorderColumns(ctx, view.ID, order, "tester"))
	_, err = svc.SaveVersion(ctx, view.ID, "v2", "", "tester")
	require.NoError(t, err)

	again, err := svc.PutSDKRows(ctx, view.ID, rows, "sdk")
	require.NoError(t, err)
	require.Len(t, again.Rows, 2, "the rows are still returned to the SDK")
	assert.Zero(t, again.Count, "an unchanged row is not a write")
	got, err := svc.Get(ctx, view.ID)
	require.NoError(t, err)
	assert.Zero(t, got.DraftChanges, "a retry after a column reorder records no edit")
}
