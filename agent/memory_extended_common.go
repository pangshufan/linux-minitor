package main

func pagesToBytes(pages, size uint64) (uint64, bool) {
	if size == 0 || pages > ^uint64(0)/size {
		return 0, false
	}
	return pages * size, true
}
