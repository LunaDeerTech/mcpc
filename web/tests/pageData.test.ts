import { expect, it, vi } from "vitest";
import { mount, flushPromises } from "@vue/test-utils";
import { defineComponent } from "vue";
import { usePageData } from "../src/composables/pageData";
it("keeps last successful content when refresh fails and recovers on retry", async () => {
  const loader = vi
    .fn()
    .mockResolvedValueOnce(["first"])
    .mockRejectedValueOnce(new Error("offline"))
    .mockResolvedValueOnce(["recovered"]);
  let state!: ReturnType<typeof usePageData<string[]>>;
  const wrapper = mount(
    defineComponent({
      setup() {
        state = usePageData<string[]>(loader);
        return () => null;
      },
    }),
  );
  await flushPromises();
  expect(state.data.value).toEqual(["first"]);
  await state.refresh();
  expect(state.data.value).toEqual(["first"]);
  expect(state.error.value).not.toBe("");
  expect(state.updated.value).not.toBe("");
  await state.refresh();
  expect(state.data.value).toEqual(["recovered"]);
  expect(state.error.value).toBe("");
  wrapper.unmount();
});
it("ignores stale responses that finish after a newer request", async () => {
  let finish!: (value: string) => void;
  const loader = vi
    .fn()
    .mockImplementationOnce(
      () =>
        new Promise<string>((resolve) => {
          finish = resolve;
        }),
    )
    .mockResolvedValueOnce("new");
  let state!: ReturnType<typeof usePageData<string>>;
  const wrapper = mount(
    defineComponent({
      setup() {
        state = usePageData<string>(loader);
        return () => null;
      },
    }),
  );
  await state.refresh();
  finish("old");
  await flushPromises();
  expect(state.data.value).toBe("new");
  wrapper.unmount();
});
