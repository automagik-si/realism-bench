package runstore

// WebCopyFile is the optional small copy of a run's showcase.mp4, relative to the run
// directory. It exists only on a server, for the run page. It is outside the paths a video may
// have on the rating pages (top level or segments/), so those never show it.
const WebCopyFile = "web/showcase.mp4"

// WebCopyMaxBytes caps one web copy. The longest scene (45 s) at the encoder's maximum rate
// needs about 34 MB, and one request of this size passes common proxy limits.
const WebCopyMaxBytes = 40 << 20

// TileFilmFile is the optional tiny film of a run for the wall of the home page, where many play at
// once. It is made from the master, like the web copy, and it is public under the run's own name.
// It has nothing in common with the light clips of the blind votes: other name, size and encoding.
const TileFilmFile = "web/tile.mp4"

// TileFilmMaxBytes caps one tile film. docs/rfc-wall-films.md has the real sizes.
const TileFilmMaxBytes = 4 << 20
