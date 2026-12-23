The nsx-operator project team welcomes contributions from the community. If you wish to contribute code and you have not signed our contributor license agreement (CLA), our bot will update the issue when you open a Pull Request. For any questions about the CLA process, please refer to our [FAQ](https://cla.vmware.com/faq).

## API conditions

Use `metav1.Condition` for status conditions in new APIs. Declare the field as follows so it can be omitted and Server-Side Apply can merge entries individually by type.

```go
// +optional
// +listType=map
// +listMapKey=type
Conditions []metav1.Condition `json:"conditions,omitempty"`
```

Preserve the condition shape of existing APIs unless the change includes a compatibility and migration plan.

