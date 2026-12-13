package xlog

// skipLeadingContRecord returns the offset in data of the first byte after the
// continuation data that opens data: the tail of a record whose header lives in
// WAL before data[0] (a segment that retention removed, or simply the previous
// segment when the caller reads one segment at a time). data[0] must be a page
// boundary; base is data[0]'s absolute WAL byte position.
//
// It mirrors XLogFindNextRecord (postgres/src/backend/access/transam/
// xlogreader.c): a page whose header carries XLP_FIRST_IS_CONTRECORD opens
// with MAXALIGN(xlp_rem_len) bytes of that tail; when they do not fit in the
// rest of the page (MAXALIGN(xlp_rem_len) >= XLOG_BLCKSZ - header size), the
// tail continues past the next page header, and THAT page's xlp_rem_len holds
// what is left of it. Upstream therefore moves to the next page and looks
// again, until it finds a page where the tail ends.
//
// M0149-0120: the single-page form `hsize + MAXALIGN(xlp_rem_len)` — used here
// before, as if the whole tail sat on the first page — lands inside the next
// page's header when a full-page image straddles the segment boundary (an
// 8 KB FPI starting 32 bytes before it). Replay then decoded xlp_rem_len as a
// record header ("bad xlog total length: xl_tot_len=9") and refused to start
// after a clean shutdown; the writer-side twin resumed appending at the same
// wrong offset.
//
// The return value is 0 when the first page does not open with continuation
// data (the caller's walk then handles that page header itself). When a page
// after the first does not continue the tail as expected — an all-zero, short,
// invalid or non-contrecord header — the skip stops at that page boundary and
// the caller's own page-header handling decides (it validates, reports, or
// ends the stream there). A result >= len(data) means the tail runs past the
// bytes the caller has.
func skipLeadingContRecord(data []byte, base int64, segSize int64, pv *xlogPageValidator) int {
	page := 0
	for {
		hsize := pageHeaderSizeAt(base+int64(page), segSize)
		if page+hsize > len(data) {
			if page == 0 {
				return 0
			}
			return len(data)
		}
		buf := data[page : page+hsize]
		if isZeroBytes(buf) {
			return page
		}
		if page > 0 && pv != nil {
			if err := pv.check(buf, uint64(base)+uint64(page)); err != nil {
				return page
			}
		}
		hdr, err := DecodeXLogPageHeader(buf)
		if err != nil || hdr.Info&XLPFirstIsContRecord == 0 {
			return page
		}
		if maxAlignXLog(int(hdr.RemLen)) >= XLOGBlockSize-hsize {
			page += XLOGBlockSize
			continue
		}
		return page + hsize + maxAlignXLog(int(hdr.RemLen))
	}
}
