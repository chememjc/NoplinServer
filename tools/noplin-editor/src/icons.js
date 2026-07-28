// Toolbar icon path data, 24x24 viewBox, stroke-drawn (feather style).
// Kept as data so the toolbar can build SVG elements with createElementNS —
// no innerHTML, no external icon font (the CSP forbids external hosts).

export const icons = {
  bold: ["M7 4h7a4 4 0 0 1 0 8H7z", "M7 12h8a4 4 0 0 1 0 8H7z"],
  italic: ["M19 4h-9", "M14 20H5", "M15 4L9 20"],
  heading: ["M4 5v14", "M14 5v14", "M4 12h10", "M18 9l3-2v12"],
  code: ["M8 7l-5 5 5 5", "M16 7l5 5-5 5"],
  codeblock: ["M4 4h16v16H4z", "M9 10l-2 2 2 2", "M15 10l2 2-2 2"],
  quote: ["M5 8h5v5H7a2 2 0 0 1-2-2z", "M10 13c0 3-2 4-4 4", "M14 8h5v5h-3a2 2 0 0 1-2-2z", "M19 13c0 3-2 4-4 4"],
  ul: ["M9 6h12", "M9 12h12", "M9 18h12", "M4.5 6h.01", "M4.5 12h.01", "M4.5 18h.01"],
  ol: ["M10 6h11", "M10 12h11", "M10 18h11", "M4 5l1.5-1v5", "M4 13.5c0-1 2-1.6 2-.2 0 .8-2 1.4-2 2.7h2.5"],
  checkbox: ["M4 5h6v6H4z", "M5.5 8l1.5 1.5L10 6.5", "M13 8h8", "M4 15h6v6H4z", "M13 18h8"],
  link: ["M10 14a4 4 0 0 0 6 .5l3-3a4 4 0 0 0-5.5-5.5l-1.5 1.5", "M14 10a4 4 0 0 0-6-.5l-3 3a4 4 0 0 0 5.5 5.5l1.5-1.5"],
  image: ["M4 5h16v14H4z", "M8.5 10.5a1.5 1.5 0 1 0 .01 0z", "M4 16l5-5 4 4 3-3 4 4"],
  table: ["M4 5h16v14H4z", "M4 10h16", "M4 15h16", "M10 5v14", "M16 5v14"],
  hr: ["M4 12h16", "M8 7h8", "M8 17h8"]
};
