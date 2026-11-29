package schemas

// RecordRef names a stored record by the kind and ID memory keys it under.
type RecordRef struct {
	Kind string
	ID   string
}

// DeleteResult is what a delete changed besides the row it was asked to delete, read inside the
// delete's transaction. Holders are records that referred to that row and stay, so memory re-reads
// them; Removed are records deleted with it that memory cannot find through a link from the deleted
// record, so memory removes them by ID.
type DeleteResult struct {
	Holders []RecordRef
	Removed []RecordRef
}
