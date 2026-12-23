package admin

// diskSpace is not read on Windows; 0, 0 means "cannot be read", and
// Self-check then says nothing about the disk.
func diskSpace(string) (free, total int64) { return 0, 0 }
