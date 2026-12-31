import { useMemo, type ReactNode } from "react";

import { parseMarkdown, type Block, type Inline } from "./markdown";

import "./markdown-view.css";

// The page already has an h1 and the viewer an h3, so a file's headings start at h4.
const headingTags = ["h4", "h5", "h6", "h6", "h6", "h6"] as const;

type RenderText = (text: string) => ReactNode;

function inline(nodes: Inline[], renderText?: RenderText): ReactNode[] {
  return nodes.map((node, index) => {
    switch (node.type) {
      case "text":
        return renderText ? renderText(node.value) : node.value;
      case "code":
        return <code key={index}>{node.value}</code>;
      case "strong":
        return <strong key={index}>{inline(node.children, renderText)}</strong>;
      case "em":
        return <em key={index}>{inline(node.children, renderText)}</em>;
      case "link":
        return (
          <a key={index} href={node.href} target="_blank" rel="noopener noreferrer nofollow" referrerPolicy="no-referrer">
            {inline(node.children)}
            <span className="artifact-md-hidden"> (opens in a new tab)</span>
          </a>
        );
    }
  });
}

function blocks(nodes: Block[], renderText?: RenderText): ReactNode[] {
  return nodes.map((node, index) => {
    switch (node.type) {
      case "heading": {
        const Tag = headingTags[node.level - 1] ?? "h6";
        return <Tag key={index}>{inline(node.children, renderText)}</Tag>;
      }
      case "paragraph":
        return <p key={index}>{inline(node.children, renderText)}</p>;
      case "code":
        return (
          <pre key={index}>
            <code>{node.value}</code>
          </pre>
        );
      case "quote":
        return <blockquote key={index}>{blocks(node.children, renderText)}</blockquote>;
      case "rule":
        return <hr key={index} />;
      case "list": {
        const items = node.items.map((item, at) => (
          <li key={at}>
            {inline(item.children, renderText)}
            {blocks(item.nested, renderText)}
          </li>
        ));
        return node.ordered ? <ol key={index}>{items}</ol> : <ul key={index}>{items}</ul>;
      }
      case "table":
        return (
          <div key={index} className="artifact-md-scroll">
            <table>
              <thead>
                <tr>
                  {node.header.map((cell, at) => (
                    <th key={at} scope="col">
                      {inline(cell, renderText)}
                    </th>
                  ))}
                </tr>
              </thead>
              <tbody>
                {node.rows.map((row, at) => (
                  <tr key={at}>
                    {row.map((cell, column) => (
                      <td key={column}>{inline(cell, renderText)}</td>
                    ))}
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        );
    }
  });
}

/** Markdown as elements. Nothing here sets innerHTML, so file text cannot become markup. */
export function MarkdownView({ source, renderText }: { source: string; renderText?: RenderText }) {
  const tree = useMemo(() => parseMarkdown(source), [source]);
  return <div className="artifact-markdown">{blocks(tree, renderText)}</div>;
}
