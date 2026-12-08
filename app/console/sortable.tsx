"use client";

import { useEffect, useRef, useState, type ReactNode } from "react";
import { closestCenter, DndContext, KeyboardSensor, MouseSensor, TouchSensor, useSensor, useSensors, type Announcements, type UniqueIdentifier } from "@dnd-kit/core";
import { rectSortingStrategy, SortableContext, sortableKeyboardCoordinates, useSortable } from "@dnd-kit/sortable";
import { CSS } from "@dnd-kit/utilities";
import { ChevronLeft, ChevronRight, GripHorizontal } from "lucide-react";

type Item = { id: string; name: string };

// A card grid the operator can rearrange while sorting is on. Cards stay inert
// meanwhile, so a press anywhere on a card drags it instead of following its
// link; touch screens start a drag after a short hold so swiping still scrolls.
// Single-pointer move buttons sit outside the drag handle so reordering never
// requires a drag gesture.
export function SortableGrid<T extends Item>({ className, items, sorting, onMove, children }: {
  className: string;
  items: T[];
  sorting: boolean;
  onMove: (active: string, over: string) => void;
  children: (item: T) => ReactNode;
}) {
  const [announcement, setAnnouncement] = useState("");
  const sensors = useSensors(
    useSensor(MouseSensor, { activationConstraint: { distance: 4 } }),
    useSensor(TouchSensor, { activationConstraint: { delay: 180, tolerance: 8 } }),
    useSensor(KeyboardSensor, { coordinateGetter: sortableKeyboardCoordinates }),
  );
  const names = new Map(items.map((item, position) => [item.id, { name: item.name, position: position + 1 }]));
  const describe = (id: UniqueIdentifier) => names.get(String(id))?.name ?? "";
  const place = (id: UniqueIdentifier | undefined) => (id == null ? undefined : names.get(String(id))?.position);
  const announcements: Announcements = {
    onDragStart: ({ active }) => `已拿起 ${describe(active.id)}`,
    onDragOver: ({ active, over }) => (over ? `${describe(active.id)} 移到第 ${place(over.id)} 位` : undefined),
    onDragEnd: ({ active, over }) => (over ? `${describe(active.id)} 放在第 ${place(over.id)} 位` : `${describe(active.id)} 回到原位`),
    onDragCancel: ({ active }) => `已取消，${describe(active.id)} 回到原位`,
  };
  function step(index: number, delta: -1 | 1) {
    const next = index + delta;
    if (next < 0 || next >= items.length) return;
    const item = items[index];
    const target = items[next];
    onMove(item.id, target.id);
    setAnnouncement(`${item.name} 已移到第 ${next + 1} 位`);
  }
  return (
    <DndContext
      sensors={sensors}
      collisionDetection={closestCenter}
      accessibility={{ announcements, screenReaderInstructions: { draggable: "按空格键拿起，用方向键移动，再按空格键放下；按 Esc 取消。" } }}
      onDragEnd={({ active, over }) => {
        setAnnouncement("");
        if (over && active.id !== over.id) onMove(String(active.id), String(over.id));
      }}
    >
      <SortableContext items={items.map((item) => item.id)} strategy={rectSortingStrategy} disabled={!sorting}>
        <div className={`${className}${sorting ? " is-sorting" : ""}`}>
          {items.map((item, index) => (
            <SortableCard
              key={item.id}
              id={item.id}
              label={item.name}
              index={index}
              total={items.length}
              sorting={sorting}
              onStep={(delta) => step(index, delta)}
            >
              {children(item)}
            </SortableCard>
          ))}
        </div>
      </SortableContext>
      <div className="sr-only" role="status" aria-live="polite" aria-atomic="true">
        {sorting ? announcement : ""}
      </div>
    </DndContext>
  );
}

function SortableCard({ id, label, index, total, sorting, onStep, children }: {
  id: string;
  label: string;
  index: number;
  total: number;
  sorting: boolean;
  onStep: (delta: -1 | 1) => void;
  children: ReactNode;
}) {
  const { attributes, listeners, setNodeRef, transform, transition, isDragging } = useSortable({ id });
  const earlierRef = useRef<HTMLButtonElement>(null);
  const laterRef = useRef<HTMLButtonElement>(null);
  const pendingFocus = useRef<"earlier" | "later" | null>(null);

  useEffect(() => {
    if (!sorting) {
      pendingFocus.current = null;
      return;
    }
    if (pendingFocus.current === "later" && index === 0 && total > 1) {
      pendingFocus.current = null;
      laterRef.current?.focus();
    } else if (pendingFocus.current === "earlier" && index === total - 1 && total > 1) {
      pendingFocus.current = null;
      earlierRef.current?.focus();
    }
  }, [index, total, sorting]);

  function move(delta: -1 | 1) {
    const next = index + delta;
    if (next < 0 || next >= total) return;
    if (delta === -1 && next === 0 && total > 1) {
      pendingFocus.current = "later";
    } else if (delta === 1 && next === total - 1 && total > 1) {
      pendingFocus.current = "earlier";
    } else {
      pendingFocus.current = null;
    }
    onStep(delta);
  }

  return (
    <div
      ref={setNodeRef}
      className={`sortable${isDragging ? " is-dragging" : ""}`}
      style={{ transform: CSS.Translate.toString(transform), transition }}
    >
      {sorting && (
        <div className="sort-controls">
          <button
            ref={earlierRef}
            type="button"
            className="icon-btn icon-btn-sm"
            aria-label={`前移 ${label}`}
            disabled={index === 0}
            onClick={() => move(-1)}
          >
            <ChevronLeft size={14} aria-hidden="true" />
          </button>
          <span className="sort-grip" aria-hidden="true" {...listeners}>
            <GripHorizontal size={16} />
          </span>
          <button
            ref={laterRef}
            type="button"
            className="icon-btn icon-btn-sm"
            aria-label={`后移 ${label}`}
            disabled={index === total - 1}
            onClick={() => move(1)}
          >
            <ChevronRight size={14} aria-hidden="true" />
          </button>
        </div>
      )}
      <div
        className="sortable-drag"
        {...(sorting ? { ...attributes, ...listeners, "aria-label": label } : {})}
      >
        <div className="sortable-body" inert={sorting}>{children}</div>
      </div>
    </div>
  );
}
