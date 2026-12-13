// SPDX-License-Identifier: AGPL-3.0-or-later
import DOMPurify from 'dompurify';
import { marked } from 'marked';

// Allow-list only: no svg, math, style, iframe, object, embed, form or input elements.
const TAGS = [
	'a',
	'abbr',
	'b',
	'blockquote',
	'br',
	'caption',
	'code',
	'col',
	'colgroup',
	'dd',
	'del',
	'details',
	'div',
	'dl',
	'dt',
	'em',
	'figcaption',
	'figure',
	'h1',
	'h2',
	'h3',
	'h4',
	'h5',
	'h6',
	'hr',
	'i',
	'img',
	'ins',
	'kbd',
	'li',
	'mark',
	'ol',
	'p',
	'pre',
	'q',
	's',
	'samp',
	'small',
	'span',
	'strike',
	'strong',
	'sub',
	'summary',
	'sup',
	'table',
	'tbody',
	'td',
	'tfoot',
	'th',
	'thead',
	'tr',
	'u',
	'ul',
	'var'
];
// No id or name (DOM clobbering), no style, no event handlers.
const ATTRS = [
	'href',
	'src',
	'alt',
	'title',
	'width',
	'height',
	'align',
	'colspan',
	'rowspan',
	'open',
	'class'
];
// http(s), mailto, #anchor, absolute path, ./ or ../, or a scheme-less relative reference.
const SAFE_URL = /^(?:https?:|mailto:|#|\/(?!\/)|\.{1,2}\/|[^:/?#]*(?:[/?#]|$))/i;

let hooked = false;
function installHooks() {
	if (hooked) return;
	hooked = true;
	DOMPurify.addHook('uponSanitizeAttribute', (_node, data) => {
		if (data.attrName === 'href' || data.attrName === 'src') {
			// Strip whitespace and control characters a browser ignores inside a scheme, then test.
			const v = data.attrValue.replace(/[\u0000- \u007f-\u009f]/g, '');
			if (!SAFE_URL.test(v)) data.keepAttr = false;
		}
	});
	DOMPurify.addHook('afterSanitizeAttributes', (node) => {
		if (node.nodeName !== 'A' || !node.hasAttribute('href')) return;
		const href = node.getAttribute('href') ?? '';
		node.removeAttribute('target');
		node.removeAttribute('rel');
		if (/^(?:https?:)?\/\//i.test(href)) {
			node.setAttribute('target', '_blank');
			node.setAttribute('rel', 'noopener noreferrer nofollow');
		}
	});
}

// renderMarkdown turns untrusted README Markdown into sanitised HTML. It returns '' wherever
// there is no DOM, so the server never emits unsanitised markup.
export function renderMarkdown(source: string | null | undefined): string {
	if (!source) return '';
	// Fail closed: under Node DOMPurify has no window (isSupported false, sanitize undefined), and
	// where sanitize exists but isSupported is false it returns its input unchanged.
	if (
		typeof window === 'undefined' ||
		!DOMPurify.isSupported ||
		typeof DOMPurify.sanitize !== 'function'
	) {
		return '';
	}
	installHooks();
	const html = marked.parse(source, { async: false }) as string;
	return DOMPurify.sanitize(html, {
		ALLOWED_TAGS: TAGS,
		ALLOWED_ATTR: ATTRS,
		ALLOW_DATA_ATTR: false,
		ALLOW_ARIA_ATTR: false
	});
}
