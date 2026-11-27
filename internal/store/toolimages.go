package store

const (
	ImagesToModel = "model"
	extractTool   = "tool" // attachments.extract for a picture a tool returned
)

// AddToolImage stores a picture a tool returned in reply version t.
func (s *ChatStore) AddToolImage(t Turn, name, mime string, data []byte) (AttachmentMeta, error) {
	a := AttachmentMeta{ID: NewID(), Kind: "image", Name: name, Mime: mime, Size: int64(len(data)), Extract: extractTool}
	_, err := s.Db.Exec(`INSERT INTO attachments (id, message_id, variant_id, kind, name, mime, size, data, extract) VALUES (?, ?, ?, 'image', ?, ?, ?, ?, ?)`,
		a.ID, t.MessageID, t.VariantID, a.Name, a.Mime, a.Size, data, extractTool)
	return a, err
}

// FillToolImages loads the bytes of the pictures tool turns send back.
func (s *ChatStore) FillToolImages(turns []HistoryTurn) {
	for i := range turns {
		for j := range turns[i].ToolImages {
			a := &turns[i].ToolImages[j]
			if a.Data != nil {
				continue
			}
			var data []byte
			if err := s.Db.QueryRow(`SELECT data FROM attachments WHERE id = ? AND extract = ?`, a.ID, extractTool).Scan(&data); err == nil {
				a.Data = data
			}
		}
	}
}
