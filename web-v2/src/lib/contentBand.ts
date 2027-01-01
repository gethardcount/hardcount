/**
 * The width of a page, in the middle of the screen. The content, the Save bar
 * of Settings and the top bar on a phone all use it. With different widths
 * their edges would not line up, which is seen only on a wide screen. The
 * space at the sides is not in it, and each has its own.
 */
// Wider than the usual 1280px, because most pages are tables and not text.
// There is a limit, because above 1024px nothing moves to a new place. It only
// gets wider, and on a very wide screen each card would be huge.
export const CONTENT_BAND = 'max-w-[1600px] mx-auto'
