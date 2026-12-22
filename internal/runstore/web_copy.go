package runstore

// WebCopyFile is the optional small copy of a run's showcase.mp4, relative to the run
// directory. It exists only on a server, for the run page. It is outside the paths a video may
// have on the rating pages (top level or segments/), so those always show masters.
const WebCopyFile = "web/showcase.mp4"

// WebCopyMaxBytes caps one web copy. The longest scene (45 s) at the encoder's maximum rate
// needs about 34 MB, and one request of this size passes common proxy limits.
const WebCopyMaxBytes = 40 << 20
