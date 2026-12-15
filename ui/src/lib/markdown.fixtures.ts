// SPDX-License-Identifier: AGPL-3.0-or-later
// Shared README fixtures. HOSTILE has one case per block, blank-line separated, with the mXSS
// payload last (an unclosed HTML block would swallow later cases).

export const HOSTILE = [
	'<script>alert(1)</script>',
	'<img src=x onerror="alert(2)">',
	'<img src="data:image/svg+xml;base64,PHN2ZyBvbmxvYWQ9YWxlcnQoMSk+" alt="svgdata">',
	'[plainjs](javascript:alert(3))',
	'[mixedjs](JaVaScRiPt:alert(4))',
	'[datahtml](data:text/html,<script>alert(5)</script>)',
	'[vbs](vbscript:msgbox(6))',
	'<a href=" javascript:alert(7)">leadspace</a>',
	'<a href="java&#x09;script:alert(8)">tabentity</a>',
	'<svg><script>alert(9)</script></svg>',
	'<math><mi>mathcontent</mi></math>',
	'<form action="javascript:alert(10)"><input name="x" autofocus></form>',
	'<iframe src="https://evil.example/"></iframe>',
	'<object data="https://evil.example/x.swf"></object>',
	'<embed src="https://evil.example/x.swf">',
	'<style>body{display:none}</style>',
	'<p style="position:fixed;top:0" onclick="alert(11)">styled</p>',
	'<a href="https://example.com/t" target="_self" onfocus="alert(12)" autofocus>targeted</a>',
	'<math><mtext><table><mglyph><style><img src=x onerror=alert(13)>'
].join('\n\n');

export const NORMAL = [
	'# Heading',
	'Some **bold** and *italic* text<br>with a break, x<sup>2</sup> and H<sub>2</sub>O, press <kbd>Ctrl</kbd>.',
	'- one\n- two',
	'```hcl\nresource "x" "y" {}\n```',
	'| a | b |\n|---|---|\n| 1 | 2 |',
	'<details><summary>More</summary>\n\nHidden text\n\n</details>',
	'[ext](https://example.com/page) [mail](mailto:a@example.com) [doc](./docs/x.md) [anchor](#section)',
	'![remote](https://example.com/i.png) ![local](./img/i.png)'
].join('\n\n');
