import { describe, expect, it } from "vitest";
import { mount } from "@vue/test-utils";
import { defineComponent } from "vue";
import EnrollmentModal from "../src/components/EnrollmentModal.vue";

const AppModalStub = defineComponent({
  props: { open: Boolean },
  template: '<div v-if="open"><slot /><slot name="footer" /></div>',
});

describe("enrollment platform selection", () => {
  it("shows and copies the PowerShell command when Windows is selected", async () => {
    const wrapper = mount(EnrollmentModal, {
      props: {
        result: {
          token: "one-time-token",
          install_command: "curl installer | sh",
          windows_install_command:
            "PowerShell installer -Token 'one-time-token'",
        },
        name: "Windows PC",
        lunaId: "luna-id",
      },
      global: {
        stubs: {
          AppModal: AppModalStub,
          RouterLink: true,
          CopyButton: true,
          ValueField: true,
        },
      },
    });
    expect(wrapper.get(".command-block code").text()).toBe(
      "curl installer | sh",
    );
    await wrapper.get("select").setValue("windows");
    expect(wrapper.get(".command-block code").text()).toBe(
      "PowerShell installer -Token 'one-time-token'",
    );
    expect(wrapper.getComponent({ name: "CopyButton" }).props("value")).toBe(
      "PowerShell installer -Token 'one-time-token'",
    );
    expect(wrapper.get(".install-steps").text()).toContain("PowerShell");
    wrapper.unmount();
  });
});
