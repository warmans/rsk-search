import { TestBed } from '@angular/core/testing';
import { describe, expect, it } from 'vitest';
import DOMPurify from 'dompurify';
import { MarkdownComponent } from './markdown.component';

function render(raw: string): HTMLElement {
  const fixture = TestBed.createComponent(MarkdownComponent);
  fixture.componentRef.setInput('raw', raw);
  fixture.detectChanges();
  return fixture.nativeElement as HTMLElement;
}

describe('MarkdownComponent', () => {
  beforeEach(() => {
    TestBed.configureTestingModule({ imports: [MarkdownComponent] });
  });

  describe('untrusted markdown', () => {
    // DOMPurify hands back its input untouched when the runtime lacks the DOM APIs it needs, which would make
    // every other test in this block pass without anything being sanitized.
    it('is sanitized in this environment', () => {
      expect(DOMPurify.isSupported).toBe(true);
    });

    it('keeps an image but drops its event handler', () => {
      const img = render('<img src=x onerror="alert(1)">').querySelector('img');
      expect(img?.getAttribute('src')).toBe('x');
      expect(img?.hasAttribute('onerror')).toBe(false);
    });

    it.each([
      ['script tags', '<script>alert(1)</script>', 'script'],
      ['event handlers that fire without interaction', '<details open ontoggle="alert(1)">x</details>', '[ontoggle]'],
      ['inline SVG animations', '<svg><animate onbegin="alert(1)" attributeName="x" dur="1s"></svg>', 'svg'],
      ['page-wide styles', '<style>body { display: none }</style>', 'style'],
      ['forms that could capture input', '<form action="https://attacker.example/"><input type="password"></form>', 'form, input'],
      ['iframes outside the supported video providers', '<iframe src="//attacker.example/"></iframe>', 'iframe'],
      ['iframes with no source', '<iframe></iframe>', 'iframe'],
    ])('removes %s', (_name, raw, selector) => {
      expect(render(raw).querySelector(selector)).toBeNull();
    });

    it('drops javascript: links but keeps the link text', () => {
      const link = render('[click me](javascript:alert(1))').querySelector('a');
      expect(link?.getAttribute('href')).toBeNull();
      expect(link?.textContent).toBe('click me');
    });

    it('keeps a supported video embed but drops attributes injected into it', () => {
      const iframe = render('<iframe src="//www.dailymotion.com/embed/video/x" onload="alert(1)"></iframe>').querySelector('iframe');
      expect(iframe?.getAttribute('src')).toBe('//www.dailymotion.com/embed/video/x');
      expect(iframe?.hasAttribute('onload')).toBe(false);
    });
  });

  describe('legitimate markdown', () => {
    it('keeps links written as markdown and as autolinks', () => {
      const el = render('[link](https://example.com/a) and <https://example.com/b>');
      expect([...el.querySelectorAll('a')].map((a) => a.getAttribute('href'))).toEqual(['https://example.com/a', 'https://example.com/b']);
    });

    it('keeps inline HTML', () => {
      expect(render('first<br />second').querySelector('br')).not.toBeNull();
    });

    it('keeps images, including ones served from this site', () => {
      const img = render('![alt](/dl/media/file/drawing.jpg)').querySelector('img');
      expect(img?.getAttribute('src')).toBe('/dl/media/file/drawing.jpg');
      expect(img?.getAttribute('alt')).toBe('alt');
    });

    it('keeps YouTube embeds written with image syntax', () => {
      const iframe = render('![](https://www.youtube.com/watch?v=NrN-oQluhd8)').querySelector('iframe');
      expect(iframe?.getAttribute('src')).toBe('//www.youtube.com/embed/NrN-oQluhd8');
      expect(iframe?.hasAttribute('allowfullscreen')).toBe(true);
    });
  });
});
