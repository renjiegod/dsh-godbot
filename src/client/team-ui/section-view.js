// A read-only host keeps the team's section settings as they are. This window
// still folds and opens a section on its own; nothing goes back to the host.

// The host's sections with this window's own folds on top. A writable host
// saves every fold, so its sections are shown as the host has them.
export function viewedSections(sections, readOnly, view) {
  const list = sections ?? []
  if (!readOnly || !view) return list
  let changed = false
  const out = list.map((section) => {
    const collapsed = view[section.id]
    if (typeof collapsed !== 'boolean' || collapsed === Boolean(section.collapsed)) return section
    changed = true
    return { ...section, collapsed }
  })
  return changed ? out : list
}

// The next `sectionView` of the `ui` source after this window folds or opens a section.
export function foldSection(view, id, collapsed) {
  if (view?.[id] === collapsed) return view
  return { ...view, [id]: collapsed }
}
