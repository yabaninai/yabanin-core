// Minimal host for mounting React DOM controls under node:test without a browser.
export function createReactHost(hash: string) {
  const window = Object.assign(new EventTarget(), {
    location: { hash, pathname: '/', search: '' },
    HTMLIFrameElement: class {},
  })
  const document = Object.assign(new EventTarget(), {
    nodeType: 9, activeElement: null, defaultView: window,
    createElement: (name: string) => new Element(name),
    createTextNode: (text: string) => new Element('#text', text),
    getElementById: (id: string) => body.select(e => e.attrs.id === id),
  })

  class Element extends EventTarget {
    nodeName: string
    tagName: string
    nodeType: number
    ownerDocument = document
    namespaceURI = 'http://www.w3.org/1999/xhtml'
    parentNode: Element | null = null
    childNodes: Element[] = []
    style = {}
    attrs: Record<string, string> = {}
    text: string
    constructor(tag: string, text = '') {
      super()
      this.nodeName = this.tagName = tag.toUpperCase()
      this.nodeType = tag === '#text' ? 3 : 1
      this.text = text
    }
    get firstChild() { return this.childNodes[0] ?? null }
    get lastChild() { return this.childNodes.at(-1) ?? null }
    get options() { return this.childNodes }
    get textContent(): string { return this.text + this.childNodes.map(child => child.textContent).join('') }
    set textContent(value: string) { this.text = value; this.childNodes = [] }
    setAttribute(name: string, value: string) { this.attrs[name] = value }
    removeAttribute(name: string) { delete this.attrs[name] }
    hasAttribute(name: string) { return Object.hasOwn(this.attrs, name) }
    appendChild(child: Element) { this.insertBefore(child, null) }
    insertBefore(child: Element, before: Element | null) {
      child.parentNode?.removeChild(child)
      child.parentNode = this
      this.childNodes.splice(before === null ? this.childNodes.length : this.childNodes.indexOf(before), 0, child)
    }
    removeChild(child: Element) { this.childNodes.splice(this.childNodes.indexOf(child), 1); child.parentNode = null }
    select(match: (e: Element) => boolean): Element | undefined {
      if (match(this)) return this
      for (const child of this.childNodes) {
        const found = child.select(match)
        if (found) return found
      }
    }
    querySelector() { return this.select(e => e.tagName === 'INPUT' || e.tagName === 'BUTTON') }
    focus() {}
  }

  const body = new Element('body')
  const container = new Element('main')
  body.appendChild(container)
  Object.assign(document, { body, documentElement: new Element('html') })
  return { container, window, globals: { window, document, HTMLElement: Element, IS_REACT_ACT_ENVIRONMENT: true } }
}
